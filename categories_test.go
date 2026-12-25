package main

import (
	"bufio"
	"strings"
	"testing"
)

// helper: swap in fake targets and restore everything afterwards
func withFakeTargets(t *testing.T, fake map[string]Target, targetList []string) {
	t.Helper()
	oldTargets, oldConf, oldArgs, oldStdin := targets, conf, args, stdinReader
	t.Cleanup(func() { targets, conf, args, stdinReader = oldTargets, oldConf, oldArgs, oldStdin })
	for k, v := range fake {
		targets[k] = v
	}
	conf.General.Targets = targetList
	conf.General.Categorize = "manual"
}

// each category-capable target must be asked separately since their
// category names may differ
func TestCheckCategoriesManualPerTarget(t *testing.T) {
	withFakeTargets(t, map[string]Target{
		"FAKEA": {name: "FakeA", getCategories: func() (Categories, error) { return Categories{"a-one", "a-two"}, nil }},
		"FAKEB": {name: "FakeB", getCategories: func() (Categories, error) { return Categories{"b-one", "b-two"}, nil }},
	}, []string{"FAKEA", "FAKEB"})
	stdinReader = bufio.NewReader(strings.NewReader("1\n2\n"))

	got := checkCategories()
	if got["FAKEA"] != "a-one" {
		t.Errorf("FAKEA category = %q, want %q", got["FAKEA"], "a-one")
	}
	if got["FAKEB"] != "b-two" {
		t.Errorf("FAKEB category = %q, want %q", got["FAKEB"], "b-two")
	}
}

// targets without category support must be skipped without consuming input
func TestCheckCategoriesManualSkipsIncapable(t *testing.T) {
	withFakeTargets(t, map[string]Target{
		"NOPE":  {name: "Nope"},
		"FAKEA": {name: "FakeA", getCategories: func() (Categories, error) { return Categories{"a-one"}, nil }},
	}, []string{"NOPE", "FAKEA"})
	stdinReader = bufio.NewReader(strings.NewReader("1\n"))

	got := checkCategories()
	if got["FAKEA"] != "a-one" {
		t.Errorf("FAKEA category = %q, want %q", got["FAKEA"], "a-one")
	}
	if _, ok := got["NOPE"]; ok {
		t.Errorf("NOPE should not have a category, got %q", got["NOPE"])
	}
}

// selecting X leaves the target without a category
func TestCheckCategoriesManualNoCategory(t *testing.T) {
	withFakeTargets(t, map[string]Target{
		"FAKEA": {name: "FakeA", getCategories: func() (Categories, error) { return Categories{"a-one"}, nil }},
	}, []string{"FAKEA"})
	stdinReader = bufio.NewReader(strings.NewReader("x\n"))

	if got := checkCategories(); len(got) != 0 {
		t.Errorf("checkCategories() = %v, want empty", got)
	}
}

// in "auto" mode the first matching category regex wins;
// unmatched and invalid regexes fall back to ""
func TestCheckCategoriesAuto(t *testing.T) {
	conf.General.Categorize = "auto"
	conf.Categories = []CategorySettings{
		{name: "movies", regex: "(x264|bluray)"},
		{name: "series", regex: "s\\d+e\\d+"},
	}

	conf.General.Targets = []string{"EXECUTE", "SABNZBD"}

	args.Title = "Some.Movie.2024.BLURAY.x264"
	if got := checkCategories(); got["SABNZBD"] != "movies" || got["EXECUTE"] != "movies" {
		t.Errorf("checkCategories() = %v, want movies for all targets", got)
	}

	args.Title = "Some.Show.S01E02"
	if got := checkCategories(); got["SABNZBD"] != "series" {
		t.Errorf("checkCategories() = %v, want series", got)
	}

	args.Title = "nothing-matching"
	if got := checkCategories(); len(got) != 0 {
		t.Errorf("checkCategories() = %v, want empty", got)
	}
}

// an invalid regex must be skipped, not abort the whole check
func TestCheckCategoriesInvalidRegex(t *testing.T) {
	conf.General.Categorize = "auto"
	conf.Categories = []CategorySettings{
		{name: "broken", regex: "([unclosed"},
		{name: "movies", regex: "x264"},
	}
	args.Title = "Some.Movie.x264"

	conf.General.Targets = []string{"SABNZBD"}
	if got := checkCategories(); got["SABNZBD"] != "movies" {
		t.Errorf("checkCategories() = %v, want movies", got)
	}
}

// consecutive reads must not lose input already buffered by a previous
// call (regression test: a fresh bufio.Reader per call discarded buffered
// input, e.g. when pasting multiple lines at once)
func TestInputReaderBufferedInput(t *testing.T) {
	old := stdinReader
	defer func() { stdinReader = old }()
	stdinReader = bufio.NewReader(strings.NewReader("1\nx\n"))

	if got := inputReader(); got != "1" {
		t.Errorf("inputReader() = %q, want %q", got, "1")
	}
	if got := inputReader(); got != "x" {
		t.Errorf("second inputReader() = %q, want %q", got, "x")
	}
}

func TestInputReaderTrimsSpace(t *testing.T) {
	old := stdinReader
	defer func() { stdinReader = old }()
	stdinReader = bufio.NewReader(strings.NewReader("  2  \r\n"))

	if got := inputReader(); got != "2" {
		t.Errorf("inputReader() = %q, want %q", got, "2")
	}
}
