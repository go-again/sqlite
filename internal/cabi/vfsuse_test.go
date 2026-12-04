package cabi

import (
	"testing"
	"time"
)

func TestVFSUsers(t *testing.T) {
	const name = "vfsuse-test"
	AcquireVFS(name)
	AcquireVFS(name)
	ran := false
	if UnregisterIfUnused(name, nil, func() { ran = true }) || ran {
		t.Fatal("unregistered with users")
	}
	ReleaseVFS(name)
	ReleaseVFS(name)
	if n := VFSUsers(name); n != 0 {
		t.Fatalf("users after release = %d, want 0", n)
	}
	if UnregisterIfUnused(name, func() bool { return true }, func() { ran = true }) || ran {
		t.Fatal("unregistered while the caller reported it in use")
	}
	if !UnregisterIfUnused(name, func() bool { return false }, func() { ran = true }) || !ran {
		t.Fatal("did not unregister an unused VFS")
	}
}

func TestOpenGuard(t *testing.T) {
	var g OpenGuard
	if !g.BeginOpen() {
		t.Fatal("BeginOpen on an open guard failed")
	}
	closed := make(chan bool)
	go func() { closed <- g.Close(func() bool { return true }) }()
	select {
	case <-closed:
		t.Fatal("Close did not wait for the open in progress")
	case <-time.After(50 * time.Millisecond):
	}
	g.EndOpen()
	if !<-closed {
		t.Fatal("Close reported false")
	}
	if g.BeginOpen() {
		t.Fatal("BeginOpen after Close succeeded")
	}
	if !g.Close(func() bool { t.Fatal("tryClose ran again on a closed guard"); return false }) {
		t.Fatal("second Close reported false")
	}

	var r OpenGuard
	if r.Close(func() bool { return false }) {
		t.Fatal("refused Close reported true")
	}
	if !r.BeginOpen() {
		t.Fatal("BeginOpen after a refused Close failed")
	}
	r.EndOpen()
}
