package main

import (
	"bytes"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestLoggerPreservesSecretsInConsoleAndDebugLog(t *testing.T) {
	stdout, debug := captureLogs(t, func() {
		args.Password = "test-pass & value"
		args.Nzblnk = "nzblnk://?h=test-header&p=" + url.QueryEscape(args.Password)
		for _, output := range []func(string, ...interface{}){Log.Info, Log.Warn, Log.Error, Log.Succ, Log.Debug} {
			output("URL %s; password %s; encoded %s; path %s; 100%% complete", args.Nzblnk, args.Password,
				url.QueryEscape(args.Password), "Example{{older-test-password}}.nzb")
		}
	})
	for name, output := range map[string]string{"console": stdout, "debug log": debug} {
		for _, secret := range []string{"nzblnk://", "test-pass & value", url.QueryEscape("test-pass & value"), "older-test-password"} {
			if !strings.Contains(output, secret) {
				t.Errorf("%s did not preserve %q", name, secret)
			}
		}
		if strings.Contains(output, "[redacted]") || !strings.Contains(output, "100% complete") {
			t.Errorf("%s altered the message or lost safe diagnostics", name)
		}
	}
}

func TestLoggerWithDebugDisabled(t *testing.T) {
	stdout, debug := captureLogs(t, func() {
		args.Debug = false
		Log.Info("visible message")
		Log.Debug("hidden message")
	})
	if !strings.Contains(stdout, "visible message") || strings.Contains(stdout, "hidden message") {
		t.Errorf("console output = %q", stdout)
	}
	if debug != "" {
		t.Errorf("debug output = %q, want empty", debug)
	}
}

func TestInitLoggerWritesToConfiguredPath(t *testing.T) {
	originalLogger, originalLoggerFile := logger, loggerFile
	t.Cleanup(func() { logger, loggerFile = originalLogger, originalLoggerFile })
	path := filepath.Join(t.TempDir(), "debug.log")
	initLogger(path)
	logger.Print("test log entry")
	logClose()

	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "test log entry") {
		t.Fatalf("log contents = %q, error = %v", data, err)
	}
}

// debug logging must initialize the log file exactly once, even from
// concurrent goroutines (regression test for the init data race; run
// with -race to verify)
func TestLoggerConcurrentInit(t *testing.T) {
	// redirect the log file into a temp dir and reset globals
	logFile = filepath.Join(t.TempDir(), "test.log")
	logInitOnce = sync.Once{}
	loggerFile = nil
	logWriter = nil
	logClosed = false
	logger = nil
	args.Debug = true
	defer func() { args.Debug = false; logClose() }()

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			Log.Debug("concurrent debug %d", n)
			Log.Info("concurrent info %d", n)
		}(i)
	}
	wg.Wait()

	if loggerFile == nil {
		t.Fatal("log file was not initialized")
	}
	if _, err := os.Stat(logFile); err != nil {
		t.Errorf("log file %q does not exist: %v", logFile, err)
	}
}

// with debug disabled nothing is written to a file
func TestLoggerDebugDisabled(t *testing.T) {
	logFile = filepath.Join(t.TempDir(), "test.log")
	logInitOnce = sync.Once{}
	loggerFile = nil
	logWriter = nil
	logClosed = false
	logger = nil
	args.Debug = false

	Log.Debug("should not be logged")
	Log.Info("console only")

	if loggerFile != nil {
		t.Error("log file was initialized despite debug being disabled")
	}
	if _, err := os.Stat(logFile); !os.IsNotExist(err) {
		t.Error("log file exists despite debug being disabled")
	}
}

func captureLogs(t *testing.T, write func()) (string, string) {
	t.Helper()
	originalArgs := args
	originalStdout := os.Stdout
	originalLogFile := logFile
	originalLogger := logger
	originalLoggerFile := loggerFile
	originalLogWriter := logWriter
	console, err := os.CreateTemp(t.TempDir(), "console")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		args = originalArgs
		os.Stdout = originalStdout
		logFile = originalLogFile
		logger = originalLogger
		loggerFile = originalLoggerFile
		logWriter = originalLogWriter
		console.Close()
	}()
	var debug bytes.Buffer
	args.Debug = true
	os.Stdout = console
	loggerFile = console // Prevent initLogger from opening the user's real log.
	logWriter = nil
	logger = log.New(&debug, "", 0)

	write()
	if _, err := console.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	if _, err := stdout.ReadFrom(console); err != nil {
		t.Fatal(err)
	}
	return stdout.String(), debug.String()
}

// closing the log while another goroutine writes must not race on the
// underlying *os.File (regression test for the signal-handler logClose;
// run with -race to verify)
func TestLoggerConcurrentClose(t *testing.T) {
	logFile = filepath.Join(t.TempDir(), "test.log")
	logInitOnce = sync.Once{}
	loggerFile = nil
	logWriter = nil
	logClosed = false
	logger = nil
	args.Debug = true
	defer func() { args.Debug = false }()

	Log.Debug("init")

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 500; i++ {
			Log.Debug("write %d", i)
		}
	}()

	logClose()
	<-done

	// writes after close must not panic - the guarded writer returns
	// os.ErrClosed which the log package discards
	Log.Debug("after close")
}

// closing while the first lazy initialization is still publishing the
// writer must not race (run with -race to verify)
func TestLoggerConcurrentCloseDuringInit(t *testing.T) {
	logFile = filepath.Join(t.TempDir(), "test.log")
	logInitOnce = sync.Once{}
	loggerFile = nil
	logWriter = nil
	logClosed = false
	logger = nil
	args.Debug = true
	defer func() { args.Debug = false; logClose() }()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				logClose()
			}
		}
	}()

	initLogger(logFile)
	close(stop)
	wg.Wait()
}

// a close that wins the shutdown race prevents later lazy initialization
// from leaving a new log file open behind the shutdown path
func TestLogCloseBeforeInit(t *testing.T) {
	logFile = filepath.Join(t.TempDir(), "test.log")
	logInitOnce = sync.Once{}
	loggerFile = nil
	logWriter = nil
	logClosed = false
	logger = nil
	args.Debug = true
	defer func() { args.Debug = false }()

	logClose()
	initLogger(logFile)
	if logWriter != nil {
		t.Fatal("writer was published despite logging being closed")
	}
	Log.Debug("write after close")
}

// logClose without an initialized logger must be a no-op
func TestLogCloseUninitialized(t *testing.T) {
	loggerFile = nil
	logWriter = nil
	logClosed = false
	logger = nil
	logClose()
}
