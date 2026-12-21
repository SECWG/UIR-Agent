package execution

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/SECWG/UIR-Agent/internal/protocol"
	"github.com/SECWG/UIR-Agent/internal/state"
)

func command(run protocol.Run, work string) (*exec.Cmd, error) {
	c := run.Command
	if c.Kind == "exec" {
		return exec.Command(c.Program, c.Args...), nil
	}
	switch c.Shell {
	case "powershell", "pwsh":
		quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
		// 在 New-Object 初始化编码前关闭模块自动加载的进度提示。
		content := "$ProgressPreference = 'SilentlyContinue'; [Console]::OutputEncoding = New-Object System.Text.UTF8Encoding($false); $OutputEncoding = [Console]::OutputEncoding; & {\n" +
			c.Content + "\n}"
		for _, a := range c.Args {
			content += " " + quote(a)
		}
		// Windows PowerShell 5.1 需要 UTF-8 BOM 才能识别脚本编码。通过文件执行可避开命令行长度限制。
		path := filepath.Join(work, "command.ps1")
		if err := os.WriteFile(path, append([]byte{0xef, 0xbb, 0xbf}, []byte(content)...), 0600); err != nil {
			return nil, err
		}
		return exec.Command(c.Shell, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", path), nil
	case "cmd":
		if len(c.Args) > 0 {
			return nil, errors.New("cmd script arguments are not supported; use exec or PowerShell")
		}
		path := filepath.Join(work, "command.cmd")
		if err := os.WriteFile(path, []byte(c.Content), 0600); err != nil {
			return nil, err
		}
		return exec.Command("cmd", "/D", "/C", path), nil
	default:
		path := filepath.Join(work, "command.sh")
		if err := os.WriteFile(path, []byte(c.Content), 0600); err != nil {
			return nil, err
		}
		return exec.Command(c.Shell, append([]string{path}, c.Args...)...), nil
	}
}

func (e *Engine) execute(ctx context.Context, record *state.Record) {
	run := record.Run
	result := protocol.EmptyResult(run.ID, "failed", "EXECUTION_FAILED", "Command could not be started")
	result.Finished = nil
	files := map[string]string{}
	var check *stopCheck
	defer func() {
		if result.State == "unknown" {
			result.Finished, result.ExitCode = nil, nil
		}
		// 准备阶段或进程启动失败时也要记录实际结束时间。
		if result.Finished == nil && result.State != "unknown" {
			finished := protocol.Timestamp()
			result.Finished = &finished
		}
		if result.Error != nil && result.State == "completed" {
			result.State = "failed"
		}
		if result.State != "completed" && result.Error == nil {
			result.Error = &protocol.Fault{Code: strings.ToUpper(result.State), Message: "Task " + result.State}
		}
		if result.Error != nil {
			message := []rune(result.Error.Message)
			if len(message) > 2048 {
				result.Error.Message = string(message[:2048])
			}
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		record.Result = result
		record.Files = files
		record.Phase = "transferring"
		if e.save(record) == nil {
			delete(e.active, run.ID)
			if check != nil && result.State == "unknown" && result.Error.Code == "STOP_UNCONFIRMED" {
				e.stopChecks[run.ID] = check
			}
			e.emitResult(record)
			e.wakeFlush()
		}
	}()
	if ctx.Err() != nil {
		result = protocol.EmptyResult(run.ID, "canceled", "", " ")
		return
	}
	taskDir := filepath.Join(e.store.Dir, "tasks", run.ID)
	work := filepath.Join(taskDir, "work")
	if err := os.MkdirAll(work, 0700); err != nil {
		result.Error.Message = fmt.Sprintf("Cannot create task workspace: %v", err)
		return
	}
	if run.Command.Kind == "deploy" {
		result = e.deploy(ctx, record)
		return
	}
	if run.Command.Kind == "collect" {
		result = e.collect(ctx, record, taskDir, files)
		return
	}
	stdout, err := os.OpenFile(filepath.Join(taskDir, "stdout.bin"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		result.Error.Message = fmt.Sprintf("Cannot create stdout file: %v", err)
		return
	}
	defer stdout.Close()
	stderr, err := os.OpenFile(filepath.Join(taskDir, "stderr.bin"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		result.Error.Message = fmt.Sprintf("Cannot create stderr file: %v", err)
		return
	}
	defer stderr.Close()
	out := &boundedWriter{file: stdout}
	errOut := &boundedWriter{file: stderr}
	cmd, err := command(run, work)
	if err != nil {
		result.Error.Message = err.Error()
		return
	}
	cmd.Dir = work
	if run.Cwd != "" {
		if !filepath.IsAbs(run.Cwd) {
			result.Error.Message = "cwd must be an absolute endpoint directory"
			return
		}
		cmd.Dir = run.Cwd
	}
	cmd.Env = []string{}
	for _, v := range os.Environ() {
		k, _, _ := strings.Cut(v, "=")
		if !strings.HasPrefix(strings.ToUpper(k), "UIR_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	for k, v := range run.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Stdout = out
	cmd.Stderr = errOut
	cmd.WaitDelay = 2 * time.Second
	e.mu.Lock()
	record.Phase = "running"
	err = e.save(record)
	e.mu.Unlock()
	if err != nil {
		return
	}
	started := protocol.Timestamp()
	result.Started = &started
	kill, closeProcess, err := StartProcess(cmd)
	if err != nil {
		result.Error = &protocol.Fault{Code: "START_FAILED", Message: err.Error()}
		return
	}
	defer closeProcess()
	e.emit(protocol.Status(run.ID, "running", ""))
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	err, stopErr, exited := waitProcess(ctx, done, kill, processStopTimeout)
	if exited {
		// 即使 Shell 收到终止信号，其他用户拥有的子进程仍可能存活。
		stopErr = errors.Join(stopErr, kill())
	}
	if stopErr != nil && ctx.Err() != nil {
		var lateWait <-chan error
		if !exited {
			lateWait = done
		}
		check = newStopCheck(cmd.Process.Pid, lateWait, errors.Is(ctx.Err(), context.DeadlineExceeded))
	}
	if !exited {
		result.State = "unknown"
		result.Error = &protocol.Fault{Code: "STOP_UNCONFIRMED", Message: stopErr.Error()}
		// Wait 可能仍在写入输出。此时不读取快照或填写结束时间，由延迟执行的 Close 阻止后续写入。
		result.Output.Stdout.Complete = false
		result.Output.Stderr.Complete = false
		return
	}
	finished := protocol.Timestamp()
	result.Finished = &finished
	result.Error = nil
	result.State = "completed"
	if cmd.ProcessState != nil {
		code := cmd.ProcessState.ExitCode()
		result.ExitCode = &code
	}
	if ctx.Err() != nil {
		result.State = "canceled"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			result.State = "timed_out"
		}
	} else if err != nil {
		result.State = "failed"
		if result.ExitCode == nil || *result.ExitCode == 0 {
			result.Error = &protocol.Fault{Code: "OUTPUT_INCOMPLETE", Message: "Output pipes did not close cleanly"}
		}
	}
	if stopErr != nil {
		result.State = "unknown"
		result.Finished = nil
		result.Error = &protocol.Fault{Code: "STOP_UNCONFIRMED", Message: stopErr.Error()}
	}
	if err = stdout.Sync(); err != nil {
		out.err = errors.Join(out.err, err)
	}
	if err = stderr.Sync(); err != nil {
		errOut.err = errors.Join(errOut.err, err)
	}
	out.err = errors.Join(out.err, stdout.Close())
	errOut.err = errors.Join(errOut.err, stderr.Close())
	setOutputWriteError(result, errors.Join(out.err, errOut.err))
	result.Output.Stdout = e.output(stdout.Name(), out, files)
	result.Output.Stderr = e.output(stderr.Name(), errOut, files)
}
