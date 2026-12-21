package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/SECWG/UIR-Agent/internal/agent"
)

const backgroundMarker = "UIR_AGENT_BACKGROUND_CHILD"

type startupResult struct {
	DeviceID string              `json:"deviceId,omitempty"`
	PID      int                 `json:"pid,omitempty"`
	Status   agent.StartupStatus `json:"status,omitempty"`
	LogPath  string              `json:"logPath,omitempty"`
	Error    string              `json:"error,omitempty"`
}

func agentArgs(o agent.Options) []string {
	args := []string{"--foreground", "--server", o.Server}
	if o.DataDir != "" && !o.DefaultDataDir {
		args = append(args, "--data-dir", o.DataDir)
	}
	if o.JoinToken != "" {
		args = append(args, "--join-token", "-")
	}
	if o.Proxy != "" {
		args = append(args, "--proxy", o.Proxy)
	}
	if o.Relay.Connect != "" {
		args = append(args, "--relay-connect", o.Relay.Connect)
	}
	if o.Relay.Listen != "" {
		args = append(args, "--relay-listen", o.Relay.Listen)
	}
	if o.Relay.Key != "" {
		args = append(args, "--relay-key", o.Relay.Key)
	}
	if o.Recover {
		args = append(args, "--recover")
	}
	if o.DisableRelay {
		args = append(args, "--relay=false")
	}
	return args
}

// startBackground 通过管道完成启动握手，身份锁和任务库由子进程持有。
// 子进程须等平台确认、父进程放行后才接收任务，避免启动失败时中断刚接收的任务。
func startBackground(ctx context.Context, o agent.Options) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(executable, agentArgs(o)...)
	for _, value := range os.Environ() {
		if !strings.EqualFold(strings.SplitN(value, "=", 2)[0], backgroundMarker) {
			cmd.Env = append(cmd.Env, value)
		}
	}
	cmd.Env = append(cmd.Env, backgroundMarker+"=1")
	detach(cmd)
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer output.Close()
	if err := cmd.Start(); err != nil {
		return err
	}
	started := false
	defer func() {
		if !started {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	if o.JoinToken != "" {
		if _, err := fmt.Fprintln(input, o.JoinToken); err != nil {
			return err
		}
	}
	ready := make(chan startupResult, 1)
	go func() {
		var result startupResult
		if err := json.NewDecoder(io.LimitReader(output, 8192)).Decode(&result); err != nil {
			result.Error = "background initialization failed: " + err.Error()
		}
		ready <- result
	}()
	// 首次连接由子进程自行计时。若超时后仍未收到回执，父进程负责回收子进程。
	timer := time.NewTimer(agent.StartupTimeout + 5*time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return agent.ErrStartupTimeout
	case result := <-ready:
		if result.Error != "" {
			return errors.New(result.Error)
		}
		if result.DeviceID == "" {
			return errors.New("background startup returned no device identity")
		}
		switch result.Status {
		case agent.StartupAlreadyOnline:
			fmt.Printf("Device %s is already online; this instance exited; the existing connection and tasks are unchanged.\n", result.DeviceID)
			return nil
		case agent.StartupLocalBusy:
			fmt.Printf("Local Agent state for device %s is in use; online status is unconfirmed; this instance exited without changing the existing process.\n", result.DeviceID)
			return nil
		case agent.StartupConnected:
		default:
			return errors.New("background startup returned an invalid status")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(input, "continue"); err != nil {
			return err
		}
		started = true
		_ = cmd.Process.Release()
		fmt.Printf("Agent started in background · PID %d · device %s\nLog: %s\nUse the platform device menu to exit.\n", result.PID, result.DeviceID, result.LogPath)
		return nil
	}
}

// startupLog 在取得实例锁前限量缓存日志，避免重复启动时轮转或截断现有日志。
type startupLog struct{ data []byte }

func (b *startupLog) Write(p []byte) (int, error) {
	n := len(p)
	b.data = append(b.data, p...)
	if len(b.data) > 32768 {
		b.data = b.data[len(b.data)-32768:]
	}
	return n, nil
}

func serveBackground(ctx context.Context, o agent.Options) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	defer os.Stdin.Close()
	approval := launcherApproval(os.Stdin, cancel)
	buffer := &startupLog{}
	log.SetOutput(buffer)
	var logs *backgroundLogs
	var reported bool
	defer func() {
		log.SetOutput(os.Stderr)
		if logs != nil {
			// 发生 panic 时只关闭普通日志，保留运行时输出崩溃堆栈所需的句柄。
			_ = logs.output.Close()
		}
	}()
	o.Background = true
	o.OnReady = func(readyCtx context.Context, deviceID string, status agent.StartupStatus) error {
		result := startupResult{DeviceID: deviceID, PID: os.Getpid(), Status: status}
		if status == agent.StartupConnected {
			var err error
			logs, err = openBackgroundLogs(o.DataDir)
			if err != nil {
				return fmt.Errorf("open background logs: %w", err)
			}
			// 通过 SetOutput 与仍在写日志的接入协程同步。
			log.SetOutput(logs.output)
			if _, err := logs.output.Write(buffer.data); err != nil {
				return err
			}
			result.LogPath = filepath.Join(o.DataDir, "agent.log")
		}
		if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
			return err
		}
		reported = true
		if status != agent.StartupConnected {
			return nil
		}
		select {
		case err := <-approval:
			if err != nil {
				return err
			}
		case <-readyCtx.Done():
			return context.Cause(readyCtx)
		}
		_ = os.Stdin.Close()
		_ = os.Stdout.Close()
		return nil
	}
	err := agent.Serve(ctx, o)
	if !reported {
		message := "background initialization ended before readiness"
		if err != nil {
			message = err.Error()
		}
		_ = json.NewEncoder(os.Stdout).Encode(startupResult{Error: message})
	}
	var restart *agent.RestartIntent
	if errors.As(err, &restart) {
		log.Print("agent restarting")
	} else if err != nil {
		log.Printf("agent stopped: %v", err)
	} else {
		log.Print("agent stopped")
	}
	if logs != nil {
		if closeErr := logs.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close background logs: %w", closeErr))
		}
	}
	return err
}

// launcherApproval 在接入重试期间也监听管道。父进程提前退出时，子进程随即停止接入。
func launcherApproval(input io.Reader, cancel context.CancelCauseFunc) <-chan error {
	result := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(input)
		var err error
		if !scanner.Scan() || scanner.Text() != "continue" {
			err = errors.New("launcher closed before startup completed (STARTUP_CANCELED); this start has stopped; retry using the same data directory")
			cancel(err)
		}
		result <- err
	}()
	return result
}
