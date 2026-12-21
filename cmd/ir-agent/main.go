package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/SECWG/UIR-Agent/internal/agent"
	"github.com/SECWG/UIR-Agent/internal/state"
)

func main() {
	var o agent.Options
	flag.StringVar(&o.Server, "server", "", "platform HTTP/HTTPS origin")
	flag.StringVar(&o.Server, "s", "", "alias for --server")
	flag.StringVar(&o.JoinToken, "join-token", "", "short-lived join code, or - to read one line from stdin")
	flag.StringVar(&o.JoinToken, "t", "", "alias for --join-token")
	flag.StringVar(&o.DataDir, "data-dir", "", "private agent state directory (reuse for reconnect)")
	flag.BoolVar(&o.Recover, "recover", false, "restore the original device using a device-bound recovery code")
	flag.StringVar(&o.Proxy, "proxy", "", "HTTP CONNECT proxy (defaults to HTTPS_PROXY / NO_PROXY)")
	flag.StringVar(&o.Relay.Connect, "relay-connect", "", "connect through a platform-configured Agent relay WSS URL")
	flag.StringVar(&o.Relay.Listen, "relay-listen", "", "accept a platform relay connection on host:port")
	flag.StringVar(&o.Relay.Key, "relay-key", "", "platform-generated relay connection key")
	relay := flag.Bool("relay", true, "allow platform-authorized connection relays (use --relay=false to disable)")
	foreground := flag.Bool("foreground", false, "run in the current terminal instead of the default background mode")
	version := flag.Bool("version", false, "print version")
	flag.Parse()
	o.DisableRelay = !*relay
	if *version {
		fmt.Println(agent.Version)
		return
	}
	if o.JoinToken == "-" {
		scanner := bufio.NewScanner(os.Stdin)
		if !scanner.Scan() {
			log.Fatal("join code missing from stdin")
		}
		o.JoinToken = strings.TrimSpace(scanner.Text())
	}
	var err error
	child := os.Getenv(backgroundMarker) == "1"
	o.RestartID = os.Getenv(restartMarker)
	_ = os.Unsetenv(restartMarker)
	if child || *foreground {
		o.DefaultDataDir = o.DataDir == ""
		o.DataDir, err = state.ResolveDataDir(o.DataDir, o.Server)
		if err != nil {
			if child {
				_ = json.NewEncoder(os.Stdout).Encode(startupResult{Error: err.Error()})
			}
			log.Fatal(err)
		}
		o.CanRestart = restartCheck()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if child {
		_ = os.Unsetenv(backgroundMarker)
		err = serveBackground(ctx, o)
	} else if *foreground {
		err = agent.Serve(ctx, o)
	} else {
		err = startBackground(ctx, o)
	}
	var restart *agent.RestartIntent
	if errors.As(err, &restart) && ctx.Err() == nil {
		err = restartAgent(ctx, o, child, restart.ID)
	}
	var uninstall *agent.UninstallIntent
	if errors.As(err, &uninstall) {
		if err = agent.FinishUninstall(uninstall); err != nil {
			log.Printf("uninstall: %v", err)
		}
		return
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Fatalf("Agent stopped: %v", err)
	}
}
