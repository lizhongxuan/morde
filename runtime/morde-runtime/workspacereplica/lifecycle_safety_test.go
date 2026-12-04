package workspacereplica

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestReplicaRunReportsUnavailablePortalAndStopsOnCancellation(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-bootstrap" {
			t.Error("replica did not use its bootstrap credential")
		}
		http.Error(w, "offline", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var reported atomic.Int32
	controller, err := New(Options{
		HostID: "h1234567", Generation: 1, PortalURL: server.URL, BootstrapCredential: "test-bootstrap",
		WorkspaceRoot: t.TempDir(), Manager: &replicaTestManager{}, PollInterval: time.Second,
		OnError: func(err error) {
			if err == nil {
				t.Error("offline portal reported no error")
			}
			reported.Add(1)
			cancel()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.Run(nil); err == nil {
		t.Fatal("replica accepted a nil context")
	}
	if err := controller.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("replica shutdown error = %v", err)
	}
	if requests.Load() != 1 || reported.Load() != 1 {
		t.Fatalf("requests=%d reported errors=%d, want one each", requests.Load(), reported.Load())
	}
}

func TestReplicaConfigurationRejectsInvalidPortalAndPolling(t *testing.T) {
	base := Options{HostID: "h1234567", Generation: 1, PortalURL: "http://127.0.0.1:1234", BootstrapCredential: "token", WorkspaceRoot: t.TempDir(), Manager: &replicaTestManager{}}
	for _, tc := range []struct {
		name   string
		mutate func(*Options)
	}{
		{"invalid host", func(v *Options) { v.HostID = "hbad" }},
		{"missing generation", func(v *Options) { v.Generation = 0 }},
		{"missing credential", func(v *Options) { v.BootstrapCredential = "" }},
		{"missing manager", func(v *Options) { v.Manager = nil }},
		{"missing workspace", func(v *Options) { v.WorkspaceRoot = "" }},
		{"unsupported URL scheme", func(v *Options) { v.PortalURL = "file:///tmp/portal" }},
		{"credentials in URL", func(v *Options) { v.PortalURL = "http://user@localhost" }},
		{"path in URL", func(v *Options) { v.PortalURL = "http://localhost/path" }},
		{"query in URL", func(v *Options) { v.PortalURL = "http://localhost/?token=x" }},
		{"poll interval too short", func(v *Options) { v.PollInterval = time.Millisecond }},
		{"poll interval too long", func(v *Options) { v.PollInterval = time.Minute + time.Second }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := base
			tc.mutate(&candidate)
			if _, err := New(candidate); err == nil {
				t.Fatal("invalid configuration was accepted")
			}
		})
	}
}

func TestReplicaFailsClosedWithoutWorkspaceCredential(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	defer server.Close()
	root := t.TempDir()
	controller, err := New(Options{
		HostID: "h1234567", Generation: 1, PortalURL: server.URL, BootstrapCredential: "bootstrap",
		WorkspaceRoot: root, Manager: &replicaTestManager{},
	})
	if err != nil {
		t.Fatal(err)
	}
	item := replicaItem{WorkspaceID: "w1234567", Directory: "w1234567", BindingVersion: 1}
	if _, err := controller.downloadAndAcknowledge(context.Background(), item, 0); err == nil {
		t.Fatal("download without a scoped credential succeeded")
	}
	if err := controller.finishUnbinding(context.Background(), item); err == nil {
		t.Fatal("unbinding without a scoped credential succeeded")
	}
	if requests.Load() != 0 {
		t.Fatal("missing workspace credential reached the portal")
	}
	if _, err := os.Stat(filepath.Join(root, item.WorkspaceID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing credential created workspace directory: %v", err)
	}
}
