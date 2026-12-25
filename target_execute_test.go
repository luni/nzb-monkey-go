package main

import (
	"archive/zip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEnsureDirectoryCreatesMissingPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "nzb")

	if err := ensureDirectory(path); err != nil {
		t.Fatalf("ensureDirectory() error = %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("created path stat error = %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("created path is not a directory")
	}
}

func TestEnsureDirectoryAcceptsExistingDirectory(t *testing.T) {
	path := t.TempDir()
	if err := ensureDirectory(path); err != nil {
		t.Fatalf("ensureDirectory() error = %v", err)
	}
}

func TestEnsureDirectoryRejectsExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nzb")
	if err := os.WriteFile(path, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}

	err := ensureDirectory(path)
	if err == nil || !strings.Contains(err.Error(), "is not a directory") {
		t.Fatalf("ensureDirectory() error = %v, want not-a-directory error", err)
	}
}

func TestExecutePushLogsPasswordFilenames(t *testing.T) {
	for _, failWrite := range []bool{false, true} {
		name := "saved file"
		if failWrite {
			name = "write error"
		}
		t.Run(name, func(t *testing.T) {
			originalExecute := conf.Execute
			t.Cleanup(func() { conf.Execute = originalExecute })
			dir := t.TempDir()
			conf.Execute = Execute{
				Nzbsavepath: dir, Passtofile: true, Dontexecute: true,
				CleanUpEnable: true, CleanUpMaxAge: 1,
			}
			oldFile := filepath.Join(dir, "Older{{older-test-password}}.nzb")
			if err := os.WriteFile(oldFile, []byte("old NZB"), 0600); err != nil {
				t.Fatal(err)
			}
			oldTime := time.Now().Add(-48 * time.Hour)
			if err := os.Chtimes(oldFile, oldTime, oldTime); err != nil {
				t.Fatal(err)
			}
			newFile := filepath.Join(dir, "Example{{current-test-password}}.nzb")
			if failWrite {
				if err := os.Mkdir(newFile, 0700); err != nil {
					t.Fatal(err)
				}
			}
			stdout, debug := captureLogs(t, func() {
				args.Title = "Example"
				args.Password = "current-test-password"
				err := execute_push("test NZB", "")
				if (err != nil) != failWrite {
					t.Fatalf("execute_push() error = %v, want failure: %v", err, failWrite)
				}
				if err != nil {
					Log.Error("%s", err)
				}
			})
			for _, output := range []string{stdout, debug} {
				if !strings.Contains(output, "older-test-password") {
					t.Error("cleanup diagnostics did not include the password-bearing filename")
				}
				if failWrite && !strings.Contains(output, "current-test-password") {
					t.Error("write error did not include the password-bearing filename")
				}
			}
			if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
				t.Fatalf("old NZB was not cleaned up: %v", err)
			}
			if !failWrite {
				if data, err := os.ReadFile(newFile); err != nil || string(data) != "test NZB" {
					t.Fatalf("saved NZB changed: data = %q, error = %v", data, err)
				}
			}
		})
	}
}

// writeFile writes a plain .nzb or a zip containing the .nzb
func TestWriteFile(t *testing.T) {
	dir := t.TempDir()

	// plain file
	path, err := writeFile(dir, "plain", "<nzb/>", false, "unused")
	if err != nil {
		t.Fatalf("writeFile plain: %v", err)
	}
	if filepath.Ext(path) != ".nzb" {
		t.Errorf("path = %q, want .nzb extension", path)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "<nzb/>" {
		t.Errorf("plain file content = %q, err=%v", data, err)
	}

	// zipped file
	path, err = writeFile(dir, "inner", "<nzb/>", true, "archive")
	if err != nil {
		t.Fatalf("writeFile zip: %v", err)
	}
	if filepath.Ext(path) != ".zip" {
		t.Errorf("path = %q, want .zip extension", path)
	}

	// verify the zip actually contains the .nzb
	archive, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("OpenReader: %v", err)
	}
	defer archive.Close()
	if len(archive.File) != 1 || archive.File[0].Name != "inner.nzb" {
		t.Fatalf("zip entries = %v, want [inner.nzb]", archive.File)
	}
	rc, err := archive.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	content, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "<nzb/>" {
		t.Errorf("zipped content = %q, want <nzb/>", content)
	}
}

// execute_push must save the NZB into an existing directory without
// prompting and sanitize odd titles into a usable filename
func TestExecutePush(t *testing.T) {
	dir := t.TempDir()
	conf.Execute = Execute{
		Nzbsavepath: dir,
		Dontexecute: true,
	}
	args.Title = `release<title>|name`

	if err := execute_push("<nzb>data</nzb>", ""); err != nil {
		t.Fatalf("execute_push: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 file in save dir, got %d", len(entries))
	}
	name := entries[0].Name()
	if filepath.Ext(name) != ".nzb" {
		t.Errorf("file = %q, want .nzb extension", name)
	}
	if strings.ContainsAny(name, "<>|") {
		t.Errorf("file = %q, want sanitized name without <>|", name)
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || string(data) != "<nzb>data</nzb>" {
		t.Errorf("file content = %q, err=%v", data, err)
	}
}

// a title consisting only of invalid characters must still produce a
// file - svach falls back to the md5 hash of the input
func TestExecutePushInvalidCharsTitle(t *testing.T) {
	dir := t.TempDir()
	conf.Execute = Execute{
		Nzbsavepath: dir,
		Dontexecute: true,
	}
	args.Title = "***"

	if err := execute_push("<nzb/>", ""); err != nil {
		t.Fatalf("execute_push: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 file in save dir, got %d", len(entries))
	}
	name := entries[0].Name()
	if name != "8a7ab20ec0ab3262ce329c7dcb399a4e.nzb" {
		t.Errorf("file = %q, want md5-hashed fallback name", name)
	}
}

// cleanup must delete old .nzb files but keep recent ones and other
// file types; .zip files are only deleted when save_as_zip is active,
// since otherwise they cannot come from this program
func TestDeleteFiles(t *testing.T) {
	dir := t.TempDir()
	conf.Execute.Category_folder = false
	conf.Execute.CleanUpMaxAge = 1 // 1 day

	old := time.Now().Add(-48 * time.Hour)
	mkFile := func(name string, age time.Time) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, age, age); err != nil {
			t.Fatal(err)
		}
		return p
	}

	oldNzb := mkFile("old.nzb", old)
	oldZip := mkFile("old.zip", old)
	oldTxt := mkFile("old.txt", old)
	newNzb := mkFile("new.nzb", time.Now())

	// with save_as_zip inactive the zip must survive - it cannot come
	// from this program and may be an unrelated user file
	conf.Execute.SaveAsZip = false
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	delete_files(entries, dir, 0)
	if _, err := os.Stat(oldZip); err != nil {
		t.Errorf("expected old.zip to be kept with save_as_zip inactive: %v", err)
	}

	// with save_as_zip active old zips are program output and must be cleaned
	conf.Execute.SaveAsZip = true
	entries, err = os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	delete_files(entries, dir, 0)

	for _, p := range []string{oldNzb, oldZip} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("expected %s to be deleted", filepath.Base(p))
		}
	}
	for _, p := range []string{oldTxt, newNzb} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("expected %s to be kept", filepath.Base(p))
		}
	}
}

// with category folders enabled, .nzb files one level deep are cleaned too
func TestDeleteFilesCategoryFolder(t *testing.T) {
	dir := t.TempDir()
	conf.Execute.Category_folder = true
	conf.Execute.CleanUpMaxAge = 1

	old := time.Now().Add(-48 * time.Hour)
	sub := filepath.Join(dir, "movies")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(sub, "old.nzb")
	if err := os.WriteFile(nested, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(nested, old, old); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	delete_files(entries, dir, 0)

	if _, err := os.Stat(nested); !os.IsNotExist(err) {
		t.Error("expected nested .nzb in category folder to be deleted")
	}
}

// a negative clean_up_max_age must not delete anything - the negative
// duration would otherwise make every file pass the age threshold
func TestExecuteCleanupNegativeMaxAge(t *testing.T) {
	dir := t.TempDir()
	conf.Execute.Category_folder = false
	conf.Execute.CleanUpMaxAge = -1

	nzb := filepath.Join(dir, "file.nzb")
	if err := os.WriteFile(nzb, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	execute_cleanup(dir)
	if _, err := os.Stat(nzb); err != nil {
		t.Error("negative clean_up_max_age deleted files - regression")
	}

	conf.Execute.CleanUpMaxAge = 1
}
