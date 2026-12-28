package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

func TestLoadConfig(t *testing.T) {
	originalConf, originalConfFile, originalArgs, originalLog := conf, confFile, args, Log
	t.Cleanup(func() { conf, confFile, args, Log = originalConf, originalConfFile, originalArgs, originalLog })
	Log.Warn = func(string, ...interface{}) {}

	cases := []struct {
		name           string
		config         string
		debugArg       bool
		wantDebug      bool
		wantTargets    []string
		wantEngines    []string
		wantCategories []CategorySettings
	}{
		{
			name: "defaults and config debug",
			config: "[GENERAL]\ntarget = EXECUTE, SABNZBD, UNKNOWN\ndebug = true\n" +
				"[CATEGORIZER]\nMovies = movie.*\n" +
				"[SEARCHENGINES]\nnzbking = 3\nnzbindex = 1\nbinsearch = 0\nunknown = 2\n",
			wantDebug:      true,
			wantTargets:    []string{"EXECUTE", "SABNZBD"},
			wantEngines:    []string{"nzbindex", "nzbking"},
			wantCategories: []CategorySettings{{name: "Movies", regex: "movie.*"}},
		},
		{
			name:        "argument debug takes precedence",
			config:      "[GENERAL]\ntarget = NZBGET\ndebug = false\n[SEARCHENGINES]\nbinsearch = 1\n",
			debugArg:    true,
			wantDebug:   true,
			wantTargets: []string{"NZBGET"},
			wantEngines: []string{"binsearch"},
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			confFile = filepath.Join(t.TempDir(), "config.txt")
			if err := os.WriteFile(confFile, []byte(test.config), 0600); err != nil {
				t.Fatal(err)
			}
			args.Debug = test.debugArg
			loadConfig()

			if !reflect.DeepEqual(conf.General.Targets, test.wantTargets) {
				t.Errorf("targets = %v, want %v", conf.General.Targets, test.wantTargets)
			}
			if !reflect.DeepEqual(conf.Searchengines, test.wantEngines) {
				t.Errorf("search engines = %v, want %v", conf.Searchengines, test.wantEngines)
			}
			if !reflect.DeepEqual(conf.Categories, test.wantCategories) {
				t.Errorf("categories = %v, want %v", conf.Categories, test.wantCategories)
			}
			if args.Debug != test.wantDebug {
				t.Errorf("debug = %v, want %v", args.Debug, test.wantDebug)
			}
			if conf.Directsearch.Connections != 20 || !conf.Directsearch.OneInstanceOnly {
				t.Errorf("direct search defaults = %+v", conf.Directsearch)
			}
		})
	}
}

const validConfig = `
[GENERAL]
target = "EXECUTE,SABNZBD"
categorize = "off"
debug = true
success_wait_time = 5

[SABNZBD]
host = "sab.local"
port = 8080
ssl = true
nzbkey = "key123"
category = "mycat"

[SEARCHENGINES]
nzbindex = 2
easynews = 2
binsearch = 1
directsearch = 0
notanengine = 1

[CATEGORIZER]
movies = "(x264|bluray)"
series = "(s\d+e\d+)"
`

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.conf")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

// loadConfig must populate conf correctly: targets, engine ordering
// (ascending weight, alphabetical on ties), categories and debug flag
func TestLoadConfigDetailed(t *testing.T) {
	originalConf, originalConfFile, originalArgs := conf, confFile, args
	t.Cleanup(func() { conf, confFile, args = originalConf, originalConfFile, originalArgs })
	args = struct{ Args }{}
	confFile = writeConfig(t, validConfig)
	loadConfig()

	if len(conf.General.Targets) != 2 || conf.General.Targets[0] != "EXECUTE" || conf.General.Targets[1] != "SABNZBD" {
		t.Errorf("Targets = %v, want [EXECUTE SABNZBD]", conf.General.Targets)
	}
	if !conf.General.Debug || !args.Debug {
		t.Error("Debug = false, want true")
	}
	if conf.Sabnzbd.Host != "sab.local" || conf.Sabnzbd.Port != 8080 || !conf.Sabnzbd.Ssl || conf.Sabnzbd.Nzbkey != "key123" {
		t.Errorf("unexpected Sabnzbd conf: %+v", conf.Sabnzbd)
	}

	// weights: binsearch=1, easynews=2, nzbindex=2 (tie broken by name),
	// directsearch=0 excluded, unknown engine excluded
	want := []string{"binsearch", "easynews", "nzbindex"}
	if !reflect.DeepEqual(conf.Searchengines, want) {
		t.Errorf("Searchengines = %v, want %v", conf.Searchengines, want)
	}

	if len(conf.Categories) != 2 || conf.Categories[0].name != "movies" || conf.Categories[1].name != "series" {
		t.Errorf("Categories = %+v, want movies then series", conf.Categories)
	}

	// defaults must survive for unconfigured directsearch values
	if !conf.Directsearch.SkipCheck {
		t.Error("Directsearch.SkipCheck = false, want default true")
	}
	if conf.Directsearch.Connections != 20 {
		t.Errorf("Directsearch.Connections = %d, want default 20", conf.Directsearch.Connections)
	}
	if !conf.Directsearch.DateCache || conf.Directsearch.DateCachePath != "" || conf.Directsearch.DateCacheSize != 1 {
		t.Errorf("unexpected date cache defaults: %+v", conf.Directsearch)
	}
}

// a NEWZNAB entry must register a dynamic engine that resolves through
// SEARCHENGINES weights like a builtin
func TestLoadConfigNewznab(t *testing.T) {
	confFile = writeConfig(t, `
[GENERAL]
target = "EXECUTE"

[SEARCHENGINES]
binsearch = 2
myindexer = 1

[NEWZNAB]
myindexer = "indexer.example.org,KEY-ABC"
broken = "justahost"
unused = "other.example.org,KEY2"
`)
	loadConfig()

	engine, ok := searchEngines["myindexer"]
	if !ok {
		t.Fatal("newznab engine 'myindexer' was not registered")
	}
	wantURL := "https://indexer.example.org/api?t=search&q=%s&apikey=KEY-ABC"
	if engine.searchURL != wantURL {
		t.Errorf("searchURL = %q, want %q", engine.searchURL, wantURL)
	}
	if engine.apikey != "KEY-ABC" {
		t.Errorf("apikey = %q, want KEY-ABC", engine.apikey)
	}
	if engine.search == nil {
		t.Error("search func not set")
	}
	// weight 1 puts it before binsearch (weight 2)
	if len(conf.Searchengines) != 2 || conf.Searchengines[0] != "myindexer" || conf.Searchengines[1] != "binsearch" {
		t.Errorf("Searchengines = %v, want [myindexer binsearch]", conf.Searchengines)
	}
	// the malformed and unused entries must not register
	if _, ok := searchEngines["broken"]; ok {
		t.Error("'broken' newznab entry must not be registered")
	}
	if _, ok := newznabEngines["unused"]; !ok {
		t.Error("valid 'unused' entry should be registered but not enabled")
	}
}

// empty entries in the comma-separated target list must be skipped
func TestLoadConfigEmptyTargetEntries(t *testing.T) {
	originalConf, originalConfFile, originalArgs := conf, confFile, args
	t.Cleanup(func() { conf, confFile, args = originalConf, originalConfFile, originalArgs })
	args = struct{ Args }{}
	confFile = writeConfig(t, `
[GENERAL]
target = "EXECUTE,,SABNZBD,"

[SEARCHENGINES]
binsearch = 1
`)
	loadConfig()

	if len(conf.General.Targets) != 2 || conf.General.Targets[0] != "EXECUTE" || conf.General.Targets[1] != "SABNZBD" {
		t.Errorf("Targets = %v, want [EXECUTE SABNZBD]", conf.General.Targets)
	}
}

// config errors exit with code 1; verified via subprocess
func TestLoadConfigExitPaths(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"unparseable ini", "[unclosed\nkey="},
		{"missing searchengines section", "[GENERAL]\ntarget = \"EXECUTE\"\n"},
		{"no searchengine enabled", "[GENERAL]\ntarget = \"EXECUTE\"\n\n[SEARCHENGINES]\nbinsearch = 0\n"},
		{"no valid targets", "[GENERAL]\ntarget = \"UNKNOWN\"\n\n[SEARCHENGINES]\nbinsearch = 1\n"},
		{"no targets at all", "[GENERAL]\ntarget = \"\"\n\n[SEARCHENGINES]\nbinsearch = 1\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfig(t, tc.content)
			cmd := exec.Command(os.Args[0], "-test.run=TestLoadConfigHelperProcess")
			cmd.Env = append(os.Environ(),
				"GO_TEST_HELPER=2",
				"TEST_CONFPATH="+path,
			)
			err := cmd.Run()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				t.Fatalf("expected exit code 1, got %v", err)
			}
		})
	}
}

// helper process for loadConfig exit tests; not a real test when run by the parent
func TestLoadConfigHelperProcess(t *testing.T) {
	if os.Getenv("GO_TEST_HELPER") != "2" {
		return
	}
	confFile = os.Getenv("TEST_CONFPATH")
	loadConfig()
	os.Exit(0) // loadConfig must not return on failure paths
}

// an existing regular config file must not trigger creation or
// registration - checkForConfig returns without side effects
func TestCheckForConfigExists(t *testing.T) {
	originalConfFile := confFile
	t.Cleanup(func() { confFile = originalConfFile })
	confFile = writeConfig(t, validConfig)
	checkForConfig() // must not exit or prompt
}

// a NEWZNAB name colliding with a builtin engine must not replace or later
// delete that builtin engine
func TestLoadConfigNewznabBuiltinCollision(t *testing.T) {
	originalConfFile := confFile
	t.Cleanup(func() { confFile = originalConfFile })
	confFile = writeConfig(t, `
[GENERAL]
target = "EXECUTE"

[SEARCHENGINES]
directsearch = 1

[NEWZNAB]
directsearch = "indexer.example.org,KEY-ABC"
`)
	loadConfig()

	engine, ok := searchEngines["directsearch"]
	if !ok {
		t.Fatal("builtin directsearch engine missing after NEWZNAB collision")
	}
	if engine.name != "NZB direct search" || engine.apikey != "" {
		t.Fatalf("builtin directsearch was replaced by NEWZNAB entry: %+v", engine)
	}
}

func TestLoadConfigDirectsearchDateCache(t *testing.T) {
	originalConfFile := confFile
	t.Cleanup(func() { confFile = originalConfFile })
	confFile = writeConfig(t, `
[GENERAL]
target = "EXECUTE"

[SEARCHENGINES]
directsearch = 1

[DIRECTSEARCH]
date_cache = false
date_cache_path = "/tmp/date-cache"
date_cache_size = 7
`)
	loadConfig()

	if conf.Directsearch.DateCache || conf.Directsearch.DateCachePath != "/tmp/date-cache" || conf.Directsearch.DateCacheSize != 7 {
		t.Fatalf("unexpected date cache config: %+v", conf.Directsearch)
	}
}
