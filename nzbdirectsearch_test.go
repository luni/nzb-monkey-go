package main

import (
	"errors"
	"testing"

	"github.com/Tensai75/fslock"
)

// acquireLock must acquire, release and re-acquire the lock file
func TestAcquireLock(t *testing.T) {
	tempPath = t.TempDir()

	lock, err := acquireLock()
	if err != nil {
		t.Fatalf("acquireLock: %v", err)
	}

	// while held, a second lock on the same file must report ErrLocked
	second := fslock.New(directSearchLockPath())
	if err := second.TryLock(); !errors.Is(err, fslock.ErrLocked) {
		t.Errorf("second TryLock err = %v, want ErrLocked", err)
	}

	if err := lock.Unlock(); err != nil {
		t.Fatalf("unlock: %v", err)
	}

	// after release, acquiring must succeed again
	lock2, err := acquireLock()
	if err != nil {
		t.Fatalf("re-acquire: %v", err)
	}
	if err := lock2.Unlock(); err != nil {
		t.Fatalf("unlock after re-acquire: %v", err)
	}
}

// directSearchServerList must fall back to the flat DIRECTSEARCH fields when
// no imported server list is present, and prefer the list when it is.
func TestDirectSearchServerList(t *testing.T) {
	defer func() { conf = Configuration{} }()

	conf.Directsearch = DirectSearch{
		Host:        "flat.example",
		Port:        119,
		Username:    "u",
		Password:    "p",
		Connections: 10,
	}
	list := directSearchServerList()
	if len(list) != 1 {
		t.Fatalf("expected single flat server, got %d", len(list))
	}
	if list[0].Host != "flat.example" || list[0].Port != 119 || list[0].Connections != 10 {
		t.Fatalf("flat server entry not populated from config: %+v", list[0])
	}

	conf.Directsearch.Servers = []UsenetServer{
		{Host: "a.example", Port: 563},
		{Host: "b.example", Port: 563},
	}
	list = directSearchServerList()
	if len(list) != 2 || list[0].Host != "a.example" || list[1].Host != "b.example" {
		t.Fatalf("imported server list not used: %+v", list)
	}
}

// validateUsenetServer must reject incomplete entries and apply the default
// connection count.
func TestValidateUsenetServer(t *testing.T) {
	bad := []UsenetServer{
		{},
		{Host: "h", Username: "u"},
		{Host: "h", Username: "u", Password: "p", Port: 0},
		{Host: "h", Username: "u", Password: "p", Port: 70000},
	}
	for i, s := range bad {
		if err := validateUsenetServer(&s); err == nil {
			t.Fatalf("server %d accepted: %+v", i, s)
		}
	}
	good := UsenetServer{Host: "h", Username: "u", Password: "p", Port: 563}
	if err := validateUsenetServer(&good); err != nil {
		t.Fatalf("valid server rejected: %v", err)
	}
	if good.Connections != 20 {
		t.Fatalf("default connections not applied: %d", good.Connections)
	}
}
