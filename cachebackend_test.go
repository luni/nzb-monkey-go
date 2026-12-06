package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBlockRange(t *testing.T) {
	// block 0 is clamped to the positive article domain
	first, last, err := blockRange(0)
	if err != nil {
		t.Fatal(err)
	}
	if first != 1 || last != cacheBlockSize-1 {
		t.Fatalf("block 0 = %d-%d, expected 1-%d", first, last, cacheBlockSize-1)
	}
	first, last, err = blockRange(1)
	if err != nil {
		t.Fatal(err)
	}
	if first != cacheBlockSize || last != 2*cacheBlockSize-1 {
		t.Fatalf("block 1 = %d-%d, expected %d-%d", first, last, cacheBlockSize, 2*cacheBlockSize-1)
	}
	// the largest block whose range still fits the platform int
	bigBlock := (uint64(math.MaxInt) - (cacheBlockSize - 1)) / cacheBlockSize
	if _, _, err := blockRange(bigBlock); err != nil {
		t.Fatalf("block %d should be valid: %v", bigBlock, err)
	}
	// beyond the int range must be rejected, not wrapped
	if _, _, err := blockRange(bigBlock + 1); err == nil {
		t.Fatalf("block %d must be rejected as overflowing", bigBlock+1)
	}
	if _, _, err := blockRange(math.MaxUint64 / 2); err == nil {
		t.Fatal("huge block id must be rejected, not wrapped")
	}
}

func TestBlockOf(t *testing.T) {
	if blockOf(1) != 0 {
		t.Fatalf("article 1 in block %d", blockOf(1))
	}
	if blockOf(cacheBlockSize-1) != 0 {
		t.Fatalf("article %d in block %d", cacheBlockSize-1, blockOf(cacheBlockSize-1))
	}
	if blockOf(cacheBlockSize) != 1 {
		t.Fatalf("article %d in block %d", cacheBlockSize, blockOf(cacheBlockSize))
	}
	// blockOf and blockRange must agree
	for _, article := range []uint64{1, 100, cacheBlockSize - 1, cacheBlockSize, 5*cacheBlockSize + 123} {
		first, last, err := blockRange(blockOf(article))
		if err != nil {
			t.Fatal(err)
		}
		if article < first || article > last {
			t.Fatalf("article %d not inside its block %d-%d", article, first, last)
		}
	}
}

func TestBlockKeyRoundtrip(t *testing.T) {
	key := blockKey(12345, "20260201", "0123456789abcdef")
	if key != "b0000012345.d20260201.0123456789abcdef.ov.gz" {
		t.Fatalf("unexpected key: %s", key)
	}
	block, dateStr, generation, ok := parseBlockKey(key)
	if !ok || block != 12345 || dateStr != "20260201" || generation != "0123456789abcdef" {
		t.Fatalf("roundtrip failed: %d %s %s %v", block, dateStr, generation, ok)
	}
	// the fallback date parses fine
	if _, dateStr, _, ok = parseBlockKey(blockKey(0, "00000000", "0123456789abcdef")); !ok || dateStr != "00000000" {
		t.Fatal("fallback date key must parse")
	}
}

func TestParseBlockKeyStrict(t *testing.T) {
	rejects := []string{
		"",
		"b12345.d20260201.0123456789abcdef.ov.gz",      // block not 10 digits
		"b0000012345.d2026201.0123456789abcdef.ov.gz",  // date not 8 digits
		"b0000012345.d20260201.0123456789abcdef.gz",    // wrong suffix
		"b0000012345.d20260201.0123456789abcdeg.ov.gz", // non-hex generation
		"b0000012345.d20260201.0123456789abcdef.ov.gz.extra",
		"x0000012345.d20260201.0123456789abcdef.ov.gz",
		"b0000012345.d20260201.012345678.ov.gz",            // short generation
		"b0000012345.d20260201.0123456789abcdef0123.ov.gz", // long generation
		"00000000000000000100-00000000000000000200.ov.gz",  // legacy format
		".fetch-12345.tmp",
	}
	for _, key := range rejects {
		if _, _, _, ok := parseBlockKey(key); ok {
			t.Fatalf("key %q must be rejected", key)
		}
	}
}

func TestNamespaceKey(t *testing.T) {
	key := namespaceKey("Alt.Binaries.Test")
	if strings.Contains(key, "..") || key == "." || key == ".." {
		t.Fatalf("namespace key must never be a dot path: %q", key)
	}
	for _, r := range key {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '.' && r != '-' {
			t.Fatalf("unexpected character %q in namespace key %q", r, key)
		}
	}
	// collision resistance: similar names must not share a key
	if namespaceKey("server1:119") == namespaceKey("server1:120") {
		t.Fatal("different inputs must not collide")
	}
	if namespaceKey("alt.binaries.a") == namespaceKey("alt/binaries/a") {
		t.Fatal("lossy replacement must not collapse distinct names")
	}
	// empty and hostile inputs stay safe
	for _, in := range []string{"", ".", "..", "../..", "/", "//", "a/b/c"} {
		k := namespaceKey(in)
		if k == "." || k == ".." || strings.Contains(k, "/") {
			t.Fatalf("namespaceKey(%q) = %q is unsafe", in, k)
		}
	}
	// very long input is bounded
	if len(namespaceKey(strings.Repeat("a", 500))) > 60 {
		t.Fatal("namespace key must be length-bounded")
	}
}

func TestSelectObjects(t *testing.T) {
	now := time.Now()
	older := cacheObject{key: "a", block: 1, published: now.Add(-time.Hour)}
	newer := cacheObject{key: "b", block: 1, published: now.Add(-time.Minute)}
	other := cacheObject{key: "c", block: 2, published: now.Add(-time.Minute)}

	// newest publication wins per block
	sel := selectObjects([]cacheObject{older, newer, other}, 0, now)
	if len(sel) != 2 || sel[1].key != "b" || sel[2].key != "c" {
		t.Fatalf("unexpected selection: %+v", sel)
	}
	// order of input must not matter
	sel = selectObjects([]cacheObject{newer, other, older}, 0, now)
	if sel[1].key != "b" {
		t.Fatalf("selection not deterministic: %+v", sel)
	}
	// key tie-break for identical publication times
	tie1 := cacheObject{key: "aaa", block: 5, published: now}
	tie2 := cacheObject{key: "bbb", block: 5, published: now}
	sel1 := selectObjects([]cacheObject{tie1, tie2}, 0, now)
	sel2 := selectObjects([]cacheObject{tie2, tie1}, 0, now)
	if sel1[5].key != sel2[5].key || sel1[5].key != "bbb" {
		t.Fatalf("tie-break not deterministic: %q vs %q", sel1[5].key, sel2[5].key)
	}
}

func TestSelectObjectsTTL(t *testing.T) {
	now := time.Now()
	fresh := cacheObject{key: "fresh", block: 1, published: now.Add(-30 * time.Minute)}
	stale := cacheObject{key: "stale", block: 2, published: now.Add(-2 * time.Hour)}
	future := cacheObject{key: "future", block: 3, published: now.Add(time.Hour)} // clock skew

	sel := selectObjects([]cacheObject{fresh, stale, future}, time.Hour, now)
	if _, ok := sel[1]; !ok {
		t.Fatal("fresh object must survive TTL filtering")
	}
	if _, ok := sel[2]; ok {
		t.Fatal("stale object must be filtered by TTL")
	}
	if _, ok := sel[3]; !ok {
		t.Fatal("future-published object must not be treated as expired")
	}
	// ttl = 0 disables expiry entirely
	sel = selectObjects([]cacheObject{stale}, 0, now)
	if _, ok := sel[2]; !ok {
		t.Fatal("ttl=0 must keep even ancient objects")
	}
	// exactly at the boundary the object is still valid
	boundary := cacheObject{key: "boundary", block: 4, published: now.Add(-time.Hour)}
	sel = selectObjects([]cacheObject{boundary}, time.Hour, now)
	if _, ok := sel[4]; !ok {
		t.Fatal("object exactly at the TTL boundary must survive")
	}
}

func TestAdvisoryDate(t *testing.T) {
	line := func(num int, date string) string {
		return fmt.Sprintf("%d\tsubject\tfrom\t%s\t<id>\t\t100\t10", num, date)
	}
	// normal case: date of the LAST valid line, not the newest date
	lines := []string{
		line(1, "Sat, 25 Jan 2025 12:00:00 +0100"),
		line(2, "Wed, 01 Jan 2020 12:00:00 +0100"),
	}
	if got := advisoryDate(lines); got != "20200101" {
		t.Fatalf("expected last-line date 20200101, got %s", got)
	}
	// unparseable trailing lines are skipped backwards
	lines = append(lines, "garbage")
	if got := advisoryDate(lines); got != "20200101" {
		t.Fatalf("expected skip of invalid trailing line, got %s", got)
	}
	// empty input falls back
	if got := advisoryDate(nil); got != "00000000" {
		t.Fatalf("expected fallback for empty block, got %s", got)
	}
	// unparseable date field falls back
	if got := advisoryDate([]string{line(1, "not-a-date")}); got != "00000000" {
		t.Fatalf("expected fallback for unparseable date, got %s", got)
	}
	// UTC conversion: +0100 noon is 11:00 UTC - same day here, but check a
	// day-crossing case
	if got := advisoryDate([]string{line(1, "Sat, 25 Jan 2025 23:30:00 -0500")}); got != "20250126" {
		t.Fatalf("expected UTC date conversion 20250126, got %s", got)
	}
}

func TestLocalBackendPublishListOpenDelete(t *testing.T) {
	backend, err := newLocalCacheBackend(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lines := []string{"100\tsubject\tfrom\tdate\t<id>\t\t100\t10"}
	obj := publishTestObject(t, backend, 7, "20250125", lines)

	objects, err := backend.listGroup(context.Background(), testServerKey, testGroupKey)
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 1 || objects[0].block != 7 {
		t.Fatalf("unexpected listing: %+v", objects)
	}
	// listAll finds it across namespaces too
	all, err := backend.listAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 {
		t.Fatalf("listAll expected 1 object, got %d", len(all))
	}
	// open streams the exact content
	rc, err := backend.open(context.Background(), obj)
	if err != nil {
		t.Fatal(err)
	}
	scan := newTestScan(context.Background(), nil, backend, "x", 0)
	gotLines, err := scan.scanGzLines(rc)
	rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(gotLines) != 1 || gotLines[0] != lines[0] {
		t.Fatalf("unexpected object content: %v", gotLines)
	}
	// delete removes exactly it
	if err := backend.delete(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	objects, _ = backend.listGroup(context.Background(), testServerKey, testGroupKey)
	if len(objects) != 0 {
		t.Fatal("object not deleted")
	}
	// unrecognized files are never listed
	dir := filepath.Join(backend.root, testServerKey, testGroupKey)
	if err := os.WriteFile(filepath.Join(dir, "garbage.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	objects, _ = backend.listGroup(context.Background(), testServerKey, testGroupKey)
	if len(objects) != 0 {
		t.Fatal("unrelated files must not be listed")
	}
}

func TestLocalBackendGenerationsAreUnique(t *testing.T) {
	backend, err := newLocalCacheBackend(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	obj1 := publishTestObject(t, backend, 3, "20250125", []string{"1\ta\tb\tc\t<d>\t\t1\t1"})
	obj2 := publishTestObject(t, backend, 3, "20250125", []string{"1\ta\tb\tc\t<d>\t\t1\t1"})
	if obj1.key == obj2.key {
		t.Fatal("two publications of the same block must have unique keys")
	}
	objects, _ := backend.listGroup(context.Background(), testServerKey, testGroupKey)
	if len(objects) != 2 {
		t.Fatalf("both generations must be listed, got %d", len(objects))
	}
	// selection picks exactly one deterministically
	sel1 := selectObjects(objects, 0, time.Now())
	sel2 := selectObjects(objects, 0, time.Now())
	if len(sel1) != 1 || sel1[3].key != sel2[3].key {
		t.Fatal("selection must be deterministic across runs")
	}
}

func TestMaintainCacheTTL(t *testing.T) {
	backend, err := newLocalCacheBackend(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fresh := publishTestObject(t, backend, 1, "20250125", []string{"1\ta\tb\tc\t<d>\t\t1\t1"})
	stale := publishTestObject(t, backend, 2, "20250125", []string{"1\ta\tb\tc\t<d>\t\t1\t1"})
	// age the stale object beyond the TTL
	oldTime := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stale.key, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	maintainCache(context.Background(), backend, 24*time.Hour, 0)
	if _, err := os.Stat(stale.key); !os.IsNotExist(err) {
		t.Fatal("expired object was not deleted")
	}
	if _, err := os.Stat(fresh.key); err != nil {
		t.Fatal("fresh object must survive")
	}
	// ttl = 0 disables expiry
	if err := os.Chtimes(fresh.key, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	maintainCache(context.Background(), backend, 0, 0)
	if _, err := os.Stat(fresh.key); err != nil {
		t.Fatal("ttl=0 must not delete anything")
	}
}

func TestMaintainCacheEvictionAcrossNamespaces(t *testing.T) {
	backend, err := newLocalCacheBackend(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// objects in two different server/group namespaces
	obj1 := publishTestObject(t, backend, 1, "20250125", []string{"1\ta\tb\tc\t<d>\t\t1\t1"})
	other, err := backend.publish(context.Background(), namespaceKey("other:119"), namespaceKey("other.group"), 9, "20250125", writeGzStaging(t, backend, []string{"1\ta\tb\tc\t<d>\t\t1\t1"}))
	if err != nil {
		t.Fatal(err)
	}
	// age obj1 so it evicts first
	oldTime := time.Now().Add(-time.Hour)
	if err := os.Chtimes(obj1.key, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	// cap at the size of the smaller object - one must go
	info, err := os.Stat(other.key)
	if err != nil {
		t.Fatal(err)
	}
	maintainCache(context.Background(), backend, 0, info.Size())
	if _, err := os.Stat(obj1.key); !os.IsNotExist(err) {
		t.Fatal("oldest object was not evicted")
	}
	if _, err := os.Stat(other.key); err != nil {
		t.Fatal("newer object in other namespace must survive")
	}
}

func TestMaintainCacheCleansStaging(t *testing.T) {
	backend, err := newLocalCacheBackend(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(backend.stagingDir(), ".fetch-old.tmp")
	fresh := filepath.Join(backend.stagingDir(), ".fetch-new.tmp")
	for _, p := range []string{stale, fresh} {
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stale, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	maintainCache(context.Background(), backend, 0, 0)
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("abandoned staging file was not cleaned")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatal("young staging file must be preserved - may belong to a running scan")
	}
}

func TestCleanLegacyCache(t *testing.T) {
	root := t.TempDir()
	groupDir := filepath.Join(root, "alt.binaries.test")
	if err := os.MkdirAll(groupDir, 0755); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(groupDir, "00000000000000000100-00000000000000000200.ov.gz")
	if err := os.WriteFile(legacy, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	cleanLegacyCache(root)
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatal("legacy file not removed")
	}
	if _, err := os.Stat(groupDir); !os.IsNotExist(err) {
		t.Fatal("emptied group dir not removed")
	}
}

func TestCleanLegacyCacheKeepsUnrelated(t *testing.T) {
	root := t.TempDir()
	groupDir := filepath.Join(root, "alt.binaries.test")
	if err := os.MkdirAll(groupDir, 0755); err != nil {
		t.Fatal(err)
	}
	keep := []string{
		"user-file.txt",
		"100-200.ov.gz", // not zero-padded: not legacy format
		"0000000000000000010-00000000000000000200.ov.gz", // wrong digit count
	}
	for _, name := range keep {
		if err := os.WriteFile(filepath.Join(groupDir, name), []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	// a legacy file that gets removed - but the dir must survive because
	// of the unrelated files
	if err := os.WriteFile(filepath.Join(groupDir, "00000000000000000100-00000000000000000200.ov.gz"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	// a symlinked directory must never be followed
	target := t.TempDir()
	linkInside := filepath.Join(target, "00000000000000000100-00000000000000000200.ov.gz")
	if err := os.WriteFile(linkInside, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "linked-group")); err != nil {
		t.Fatal(err)
	}
	// v2 content must never be touched
	v2file := filepath.Join(root, cacheLayoutVersion, "srv", "grp", "b0000000001.d20250125.0123456789abcdef.ov.gz")
	if err := os.MkdirAll(filepath.Dir(v2file), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v2file, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}

	cleanLegacyCache(root)

	for _, name := range keep {
		if _, err := os.Stat(filepath.Join(groupDir, name)); err != nil {
			t.Fatalf("unrelated file %s must survive", name)
		}
	}
	if _, err := os.Stat(groupDir); err != nil {
		t.Fatal("group dir with unrelated files must survive")
	}
	if _, err := os.Stat(linkInside); err != nil {
		t.Fatal("file inside symlinked dir must never be touched")
	}
	if _, err := os.Stat(v2file); err != nil {
		t.Fatal("v2 content must never be touched")
	}
}

func TestValidateS3Config(t *testing.T) {
	valid := s3Config{
		endpoint:  "https://s3.example.com",
		region:    "garage",
		bucket:    "cache",
		prefix:    "pfx",
		accessKey: "ak",
		secretKey: "sk",
		pathStyle: true,
	}
	cfg, err := validateS3Config(valid)
	if err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if cfg.region != "garage" || cfg.bucket != "cache" {
		t.Fatalf("unexpected normalization: %+v", cfg)
	}
	// empty endpoint is fine (AWS default)
	valid.endpoint = ""
	if _, err := validateS3Config(valid); err != nil {
		t.Fatalf("empty endpoint must be accepted: %v", err)
	}
	// missing bucket/credentials rejected without leaking secrets
	for _, mutate := range []func(*s3Config){
		func(c *s3Config) { c.bucket = "" },
		func(c *s3Config) { c.accessKey = "" },
		func(c *s3Config) { c.secretKey = "" },
		func(c *s3Config) { c.bucket = "has/slash" },
		func(c *s3Config) { c.endpoint = "not-a-url" },
		func(c *s3Config) { c.endpoint = "ftp://x" },
		func(c *s3Config) { c.prefix = "../escape" },
	} {
		c := valid
		mutate(&c)
		if _, err := validateS3Config(c); err == nil {
			t.Fatalf("config must be rejected: %+v", c)
		} else if strings.Contains(err.Error(), "sk") && c.secretKey != "" {
			t.Fatal("error must never contain secrets")
		}
	}
	// prefix slashes are trimmed
	c := valid
	c.prefix = "/some/prefix/"
	cfg, err = validateS3Config(c)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.prefix != "some/prefix" {
		t.Fatalf("prefix not normalized: %q", cfg.prefix)
	}
}
