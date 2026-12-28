package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/Tensai75/nntpDirectSearch"
)

func datePoint(n int, day int) nntpDirectSearch.DatePoint {
	return nntpDirectSearch.DatePoint{Article: n, Date: time.Unix(1_700_000_000+int64(day)*86400, 0)}
}

func TestDirectsearchDateCache(t *testing.T) {
	dir := t.TempDir()
	c := newDirectsearchDateCache(dir, "News.Example.com:563", 1<<20)
	g := c.groupCache("a.b.test", 1, 1_000_000)
	if len(g.Points("a.b.test")) != 0 {
		t.Fatal("cache is not empty")
	}
	g.Add("a.b.test", []nntpDirectSearch.DatePoint{
		datePoint(100, 0),
		datePoint(150, 0), // same day: the newest observation wins
		datePoint(200, 1),
		{Article: 0, Date: time.Unix(1_700_000_000, 0)},
		{Article: 300},
	})
	if got := g.Points("a.b.test"); len(got) != 2 || got[0].Article != 150 || got[1].Article != 200 {
		t.Fatalf("points = %+v", got)
	}

	fresh := newDirectsearchDateCache(dir, "news.example.com:563", 1<<20)
	if got := fresh.points("a.b.test", 1, 1_000_000); len(got) != 2 {
		t.Fatalf("reloaded points = %+v", got)
	}

	// Another process adds a day meanwhile; a later write must keep it.
	other := newDirectsearchDateCache(dir, "news.example.com:563", 1<<20)
	other.add("a.b.test", 1, 1_000_000, []nntpDirectSearch.DatePoint{datePoint(500, 5)})
	c.add("a.b.test", 1, 1_000_000, []nntpDirectSearch.DatePoint{datePoint(400, 4)})
	fresh = newDirectsearchDateCache(dir, "news.example.com:563", 1<<20)
	if got := fresh.points("a.b.test", 1, 1_000_000); len(got) != 4 {
		t.Fatalf("merged points = %+v", got)
	}

	info, err := os.Stat(c.path("a.b.test"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("cache file mode = %o, want 0600", info.Mode().Perm())
	}
}

func TestDirectsearchDateCacheResetAndRange(t *testing.T) {
	dir := t.TempDir()
	c := newDirectsearchDateCache(dir, "srv", 1<<20)
	c.add("g", 100, 2_000, []nntpDirectSearch.DatePoint{datePoint(500, 0), datePoint(1_500, 1)})

	// Normal forward movement keeps the points; expired points are filtered.
	if got := c.points("g", 600, 2_500); len(got) != 1 || got[0].Article != 1_500 {
		t.Fatalf("points after normal movement = %+v", got)
	}
	// A lower first or last article means the article numbering was reset.
	if got := c.points("g", 50, 2_500); len(got) != 0 {
		t.Fatalf("points after first-article reset = %+v", got)
	}
	c = newDirectsearchDateCache(dir, "srv", 1<<20)
	if got := c.points("g", 100, 1_000); len(got) != 0 {
		t.Fatalf("points after last-article reset = %+v", got)
	}
}

func TestDirectsearchDateCacheCorruptLines(t *testing.T) {
	dir := t.TempDir()
	c := newDirectsearchDateCache(dir, "srv", 1<<20)
	if err := os.MkdirAll(c.dir, 0700); err != nil {
		t.Fatal(err)
	}
	content := "# garbage\nnot a point\n1 nope\n-2 1700000000\n123 1700000000\n456 1700086400 extra\n"
	if err := os.WriteFile(c.path("g"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	got := c.points("g", 1, 1_000)
	if len(got) != 1 || got[0].Article != 123 {
		t.Fatalf("points = %+v", got)
	}
}

func TestDirectsearchDateCacheMaintain(t *testing.T) {
	dir := t.TempDir()
	c := newDirectsearchDateCache(dir, "srv", 250)
	for i, group := range []string{"old", "middle", "new"} {
		c.add(group, 1, 10_000, []nntpDirectSearch.DatePoint{datePoint(100+i, i)})
		path := c.path(group)
		old := time.Now().Add(time.Duration(i-3) * time.Hour)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.maintain(); err != nil {
		t.Fatal(err)
	}
	var total int64
	if err := filepath.Walk(c.root, func(path string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if total > 250 {
		t.Fatalf("cache size = %d, want <= 250", total)
	}
}

func TestDirectsearchDateCacheEstimateWindow(t *testing.T) {
	dir := t.TempDir()
	c := newDirectsearchDateCache(dir, "srv", 1<<20)
	day := func(i int) time.Time { return time.Unix(1_700_000_000+int64(i)*86400, 0) }
	c.add("g", 1, 4_000, []nntpDirectSearch.DatePoint{
		{Article: 1_000, Date: day(0)},
		{Article: 2_000, Date: day(1)},
		{Article: 3_000, Date: day(2)},
	})
	from, to := day(0).Add(12*time.Hour), day(1).Add(12*time.Hour)
	first, last, ok := c.estimateWindow("g", from, to)
	if !ok {
		t.Fatal("estimate failed")
	}
	if first >= 1_500 || last <= 2_500 {
		t.Fatalf("estimate = %d-%d, want around 1500-2500", first, last)
	}
	if _, _, ok := c.estimateWindow("missing", from, to); ok {
		t.Fatal("estimate succeeded without cached points")
	}
}
