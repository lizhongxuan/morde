package syncnodequota

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestListenDoesNotReplaceLiveOrNonSocketPaths(t *testing.T) {
	directory := newSocketTestDir(t, os.Getegid())
	socket := filepath.Join(directory, "quota.sock")
	endpoint, err := Listen(socket, "u1234567", &fakeService{}, os.Getegid())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := endpoint.Close(); err != nil {
			t.Errorf("close endpoint: %v", err)
		}
	})
	if _, err := Listen(socket, "u1234567", &fakeService{}, os.Getegid()); err == nil {
		t.Fatal("a second listener replaced the live socket")
	}
	connection, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatalf("original listener was damaged: %v", err)
	}
	_ = connection.Close()
	if err := endpoint.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(socket, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(socket, "u1234567", &fakeService{}, os.Getegid()); err == nil {
		t.Fatal("regular file was replaced by a socket")
	}
	if data, err := os.ReadFile(socket); err != nil || string(data) != "keep" {
		t.Fatalf("occupied socket path changed: %q err=%v", data, err)
	}
}

func TestEndpointClosePreservesReplacementSocket(t *testing.T) {
	directory := newSocketTestDir(t, os.Getegid())
	socket := filepath.Join(directory, "quota.sock")
	endpoint, err := Listen(socket, "u1234567", &fakeService{}, os.Getegid())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(socket); err != nil {
		t.Fatal(err)
	}
	replacement, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := replacement.Close(); err != nil {
			t.Errorf("close replacement socket: %v", err)
		}
	})
	if err := endpoint.Close(); err != nil {
		t.Fatal(err)
	}
	if err := endpoint.Close(); err != nil {
		t.Fatalf("repeated close: %v", err)
	}
	if info, err := os.Lstat(socket); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("replacement socket was removed: %v", err)
	}
}

func TestListenRejectsWritableAncestor(t *testing.T) {
	ancestor := newSocketTestDir(t, os.Getegid())
	if err := os.Chmod(ancestor, 0o777); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(ancestor, "child")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0o710|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(filepath.Join(directory, "quota.sock"), "u1234567", &fakeService{}, os.Getegid()); err == nil || !strings.Contains(err.Error(), "ancestors must not be writable") {
		t.Fatalf("socket under writable non-sticky ancestor was not rejected for its permissions: %v", err)
	}
}

func TestEndpointRejectsMissingEndpointAndAllowsNilClose(t *testing.T) {
	var endpoint *Endpoint
	if err := endpoint.Close(); err != nil {
		t.Fatalf("close nil endpoint: %v", err)
	}
	if err := endpoint.Serve(context.Background()); err == nil {
		t.Fatal("nil endpoint started serving")
	}
}
