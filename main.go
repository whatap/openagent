package main

// OpenAgent - A Prometheus metrics collector for WHATAP
//
// This application collects metrics from Prometheus endpoints and sends them to the WHATAP server.
// It can run in two modes:
// 1. Supervisor mode (default): Manages a worker process and monitors its health
// 2. Worker mode (with "foreground" argument): Performs the actual metrics collection and sending

import (
	"fmt"
	"github.com/whatap/golib/logger/logfile"
	"github.com/whatap/golib/util/dateutil"
	"log"
	"net/http"
	_ "net/http/pprof"
	"open-agent/open"
	"open-agent/pkg/config"
	"open-agent/pkg/healthevent"
	"open-agent/pkg/rdsevent"
	"os"
	"os/signal"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var (
	version    string // Version of the application
	commitHash string // Git commit hash
	buildTime  string // Build timestamp
)

// bootAgent starts the collector session, scrapers and senders. It is a
// variable so the process-level shutdown tests can replace the network boot.
var bootAgent = open.BootOpenAgent

// startPprofServer starts the pprof HTTP server for performance profiling
func startPprofServer(logger *logfile.FileLogger) {
	// Get pprof port from environment variable, default to 6060
	pprofPortStr := os.Getenv("PPROF_PORT")
	if pprofPortStr == "" {
		pprofPortStr = "6060"
	}

	pprofPort, err := strconv.Atoi(pprofPortStr)
	if err != nil {
		logger.Infoln("pprof", "Invalid PPROF_PORT value, using default 6060")
		pprofPort = 6060
	}

	pprofAddr := fmt.Sprintf(":%d", pprofPort)

	go func() {
		logger.Infoln("pprof", fmt.Sprintf("Starting pprof server on %s", pprofAddr))
		logger.Infoln("pprof", "Available endpoints:")
		logger.Infoln("pprof", fmt.Sprintf("  - CPU Profile: http://localhost%s/debug/pprof/profile", pprofAddr))
		logger.Infoln("pprof", fmt.Sprintf("  - Heap Profile: http://localhost%s/debug/pprof/heap", pprofAddr))
		logger.Infoln("pprof", fmt.Sprintf("  - Goroutine Profile: http://localhost%s/debug/pprof/goroutine", pprofAddr))
		logger.Infoln("pprof", fmt.Sprintf("  - All Profiles: http://localhost%s/debug/pprof/", pprofAddr))

		if err := http.ListenAndServe(pprofAddr, nil); err != nil {
			logger.Infoln("pprof", fmt.Sprintf("Failed to start pprof server: %v", err))
		}
	}()
}

func run(home string, logger *logfile.FileLogger) {
	// Set up signal handling for graceful shutdown
	stopper := make(chan os.Signal, 1)
	signal.Notify(stopper, os.Interrupt, syscall.SIGINT, syscall.SIGTERM)

	// Start pprof HTTP server for performance profiling
	startPprofServer(logger)

	// Enable CPU profiling
	runtime.SetCPUProfileRate(1)

	// Set up signal handling for crash dumps
	dump := make(chan os.Signal, 1)
	signal.Notify(dump, syscall.SIGSEGV, syscall.SIGABRT)
	go func() {
		<-dump
		// Create stack dump

		if home == "" {
			home = os.Getenv("WHATAP_HOME")
			if home == "" {
				home = "./"
			}
		}

		stackFile := fmt.Sprintf("%s/logs/stack-%s.dump", home, dateutil.YYYYMMDD(dateutil.Now()))
		f, err := os.Create(stackFile)
		if err != nil {
			log.Fatal(err)
		}
		defer func(f *os.File) {
			err := f.Close()
			if err != nil {
				logger.Infoln("run", "Error closing stack dump file", err)
			}
		}(f)

		err = pprof.Lookup("goroutine").WriteTo(f, 1)
		if err != nil {
			logger.Infoln("run", "Error writing stack dump file", err)
			return
		}

		os.Exit(1)
	}()

	// Start the agent. BootOpenAgent blocks in secure.StartNet until the first
	// collector connection opens, so it runs in the background and a
	// termination signal is honored at any point of the boot.
	go bootAgent(version, commitHash, buildTime, logger)

	sig := <-stopper
	// Println is not level-gated; FileLogger drops Infoln at its default WARN level.
	logger.Println("run", "Received termination signal, shutting down:", sig)
}

func exitOnStdinClose(logger *logfile.FileLogger) {
	ppid := os.Getppid()
	for {
		if ppid != os.Getppid() {
			logger.Infoln("exit", "exit master", ppid, os.Getppid())
			os.Exit(0)
		}
		time.Sleep(1 * time.Second)
	}
}

func main() {

	// Print only the version and exit (e.g. `./openagent version`). Handled
	// before the banner/startup so the output is a bare version string usable
	// in scripts.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "-v", "--version":
			v := version
			if v == "" {
				v = "dev"
			}
			// build date: buildTime is injected at build time (RFC3339, e.g.
			// 2026-07-10T08:00:00Z); show only the date portion.
			bd := buildTime
			if bd == "" {
				bd = "unknown"
			} else if i := strings.Index(bd, "T"); i > 0 {
				bd = bd[:i]
			}
			fmt.Printf("version: %s\nbuild date: %s\n", v, bd)
			return
		case rdsevent.DryRunCommand:
			// One RDS DescribeEvents round printed as JSON; nothing is sent.
			os.Exit(rdsevent.DryRunMain(os.Args[2:], os.Stdout, os.Stderr))
		case healthevent.DryRunCommand:
			// One AWS Health DescribeEvents round printed as JSON; nothing is sent.
			os.Exit(healthevent.DryRunMain(os.Args[2:], os.Stdout, os.Stderr))
		}
	}

	// Set version to environment variable for use by other packages
	if version != "" {
		os.Setenv("WHATAP_VERSION", version)
	}

	printWhatap := fmt.Sprint("\n" +
		" _      ____       ______WHATAP-OPEN-AGENT\n" +
		"| | /| / / /  ___ /_  __/__ ____\n" +
		"| |/ |/ / _ \\/ _ `// / / _ `/ _ \\\n" +
		"|__/|__/_//_/\\_,_//_/  \\_,_/ .__/\n" +
		"                          /_/\n" +
		"Just Tap, Always Monitoring\n")
	fmt.Println(printWhatap)

	// Check if version is set from environment variable
	if len(os.Args) > 1 {
		arg1 := os.Args[1]
		if arg1 == "foreground" {
			if config.IsDebugEnabled() {
				fmt.Println("mode:foreground")
			}

			// Check if we have a second argument
			if len(os.Args) > 2 {
				arg2 := os.Args[2]
				if arg2 == "standalone" {
					if config.IsDebugEnabled() {
						fmt.Println("Standalone configuration mode: enabled")
					}
					// Force standalone configuration mode
					config.SetForceStandaloneMode(true)
				}
			}

			//worker
			openHome := os.Getenv("WHATAP_OPEN_HOME")
			logger := logfile.NewFileLogger(logfile.WithOnameLogID("open", "OPEN-AGENT"), logfile.WithHomePath(openHome))
			go exitOnStdinClose(logger)
			run(openHome, logger)
			return
		} else if arg1 == "standalone" {
			if config.IsDebugEnabled() {
				fmt.Println("Standalone mode: enabled")
			}
			config.SetForceStandaloneMode(true)
		}
	}

	if config.IsDebugEnabled() {
		fmt.Println("mode:default (worker)")
	}

	openHome := os.Getenv("WHATAP_OPEN_HOME")
	logger := logfile.NewFileLogger(logfile.WithOnameLogID("open", "OPEN-AGENT"), logfile.WithHomePath(openHome))

	run(openHome, logger)
}
