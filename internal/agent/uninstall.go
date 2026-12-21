package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/SECWG/UIR-Agent/internal/diagnostics"
	"github.com/SECWG/UIR-Agent/internal/execution"
	"github.com/SECWG/UIR-Agent/internal/protocol"
	"github.com/SECWG/UIR-Agent/internal/state"
)

type uninstallRequest struct {
	Type  string `json:"type"`
	ID    string `json:"id"`
	Token string `json:"receipt_token"`
}

type uninstallPlan struct {
	ID         string `json:"id"`
	Token      string `json:"token"`
	Server     string `json:"server"`
	Executable string `json:"executable"`
	SHA256     string `json:"sha256"`
	DataDir    string `json:"dataDir"`
	Proxy      string `json:"proxy"`
	PID        int    `json:"pid"`
}

type uninstallResult struct {
	Status    string   `json:"status"`
	Residuals []string `json:"residuals"`
}

// UninstallIntent 在 Serve 关闭文件、终端和任务库后交给启动入口完成清理。
type UninstallIntent struct {
	directory  *os.Root
	useDefault bool
	finish     func(uninstallResult) error
	abort      func()
}

func (*UninstallIntent) Error() string { return "client uninstall requested" }

func prepareUninstall(e *execution.Engine, raw []byte, o Options, id state.Identity) (*UninstallIntent, error) {
	// 独立清理进程只能直连平台发送回执。经中继接入时拒绝卸载，避免绕过中继或提前删除身份。
	if o.Relay.Enabled() {
		return nil, errors.New("UNINSTALL_UNAVAILABLE_VIA_RELAY")
	}
	var request uninstallRequest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || request.Type != "uninstall_request" ||
		!protocol.ValidID(request.ID) || !regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`).MatchString(request.Token) {
		return nil, errors.New("UNINSTALL_REQUEST_INVALID")
	}
	var intent *UninstallIntent
	err := e.PrepareUninstall(func(dir string) error {
		var err error
		intent, err = prepareUninstallIntent(request, o, id, dir)
		return err
	})
	return intent, err
}

func prepareUninstallIntent(request uninstallRequest, o Options, id state.Identity, dir string) (*UninstallIntent, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, errors.New("UNINSTALL_PATH_UNAVAILABLE")
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return nil, errors.New("UNINSTALL_PATH_UNAVAILABLE")
	}
	file, err := os.Open(executable)
	if err != nil {
		return nil, errors.New("UNINSTALL_PATH_UNAVAILABLE")
	}
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	file.Close()
	if err != nil {
		return nil, errors.New("UNINSTALL_PATH_UNAVAILABLE")
	}
	directory, err := openUninstallDir(dir)
	if err != nil {
		return nil, errors.New("UNINSTALL_PATH_UNAVAILABLE")
	}
	plan := uninstallPlan{ID: request.ID, Token: request.Token, Server: id.Server, Executable: executable,
		SHA256: hex.EncodeToString(hash.Sum(nil)), DataDir: dir, Proxy: o.Proxy, PID: os.Getpid()}
	finish, abort, err := prepareUninstallCleanup(plan)
	if err != nil {
		directory.Close()
		return nil, err
	}
	return &UninstallIntent{
		directory:  directory,
		useDefault: o.DefaultDataDir && executableOutsideDataDir(dir, executable),
		finish:     finish,
		abort: func() {
			directory.Close()
			abort()
		},
	}, nil
}

// executableOutsideDataDir 判断能否整目录清理，避免误删尚未单独校验哈希的程序文件。
func executableOutsideDataDir(dir, executable string) bool {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	relative, err := filepath.Rel(resolved, executable)
	return err == nil && !filepath.IsLocal(relative)
}

// openUninstallDir 在确认卸载前打开目录。关闭任务库和日志后仍须核对路径指向同一目录。
func openUninstallDir(dir string) (*os.Root, error) {
	if !filepath.IsAbs(dir) || filepath.Dir(filepath.Clean(dir)) == filepath.Clean(dir) {
		return nil, errors.New("invalid data directory")
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("data directory must be a real directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil, errors.New("data directory changed before uninstall")
	}
	return root, nil
}

func removeAgentData(root *os.Root, useDefault bool) []string {
	dir := root.Name()
	info, err := root.Stat(".")
	current, pathErr := os.Lstat(dir)
	if err != nil || pathErr != nil || !os.SameFile(info, current) {
		root.Close()
		return []string{dir}
	}
	owned := state.OwnsDataDir(root, info)
	wholeDir := useDefault && owned
	var residuals []string
	if wholeDir {
		residuals = removeManagedContents(root)
	} else {
		residuals = removeKnownAgentFiles(root)
	}
	if owned && len(residuals) == 0 {
		if err := root.Remove(state.ManagedDirMarker); err != nil && !errors.Is(err, os.ErrNotExist) {
			residuals = append(residuals, filepath.Join(dir, state.ManagedDirMarker))
		}
	}
	root.Close()
	current, err = os.Lstat(dir)
	if err == nil && os.SameFile(info, current) {
		err = os.Remove(dir)
		if !wholeDir && errors.Is(err, os.ErrExist) {
			return residuals // 用户自有文件可以留在目录中。
		}
	} else if err == nil {
		return append(residuals, dir)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		residuals = append(residuals, dir)
	}
	return residuals
}

func removeManagedContents(root *os.Root) []string {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return []string{root.Name()}
	}
	residuals := []string{}
	for _, entry := range entries {
		if entry.Name() == state.ManagedDirMarker {
			continue // 保留归属标记，便于清理中断后继续核验。
		}
		if err := root.RemoveAll(entry.Name()); err != nil {
			residuals = append(residuals, filepath.Join(root.Name(), entry.Name()))
		}
	}
	return residuals
}

func removeKnownAgentFiles(root *os.Root) []string {
	residuals := []string{}
	dir := root.Name()
	if err := root.RemoveAll("tasks"); err != nil {
		residuals = append(residuals, filepath.Join(dir, "tasks"))
	}
	ownedFiles := append([]string{"state.db", "identity.json", "identity.lock", "recovery.pending.json"}, diagnostics.OwnedFiles()...)
	for _, name := range ownedFiles {
		if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			residuals = append(residuals, filepath.Join(dir, name))
		}
	}
	return residuals
}

func FinishUninstall(intent *UninstallIntent) error {
	result := uninstallResult{Status: "completed", Residuals: removeAgentData(intent.directory, intent.useDefault)}
	if len(result.Residuals) != 0 {
		result.Status = "partial"
	}
	return intent.finish(result)
}

func reportUninstall(plan uninstallPlan, result uninstallResult) error {
	client, _, err := Client(Options{Server: plan.Server, Proxy: plan.Proxy})
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	data, _ := json.Marshal(result)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for attempt := 0; attempt < 3; attempt++ {
		req, _ := http.NewRequestWithContext(ctx, "POST", plan.Server+"/v1/agent/uninstall/"+plan.ID+"/complete", bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+plan.Token)
		req.Header.Set("Content-Type", "application/json")
		res, sendErr := client.Do(req)
		if sendErr == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return nil
			}
			if res.StatusCode < 500 {
				return errors.New("UNINSTALL_RECEIPT_REJECTED")
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return errors.New("UNINSTALL_RECEIPT_UNCONFIRMED")
}
