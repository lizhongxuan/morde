package runtimebrowser

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestISODateObservationWithRealHTTPSPage runs the actual browser controller
// and CDP against an isolated HTTPS fixture. Set MORDE_TEST_CHROME_HEADLESS_SHELL
// to a sandbox-capable Chrome Headless Shell executable to opt in.
func TestISODateObservationWithRealHTTPSPage(t *testing.T) {
	browser := os.Getenv("MORDE_TEST_CHROME_HEADLESS_SHELL")
	if browser == "" {
		t.Skip("set MORDE_TEST_CHROME_HEADLESS_SHELL to exercise real CDP navigation")
	}
	const ordinaryPage = `<!doctype html><time id="weekly">2027-01-15</time>`
	fixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		switch r.URL.Path {
		case "/baseline":
			_, _ = fmt.Fprint(w, `<!doctype html><time id="weekly">2027-01-02</time>`)
		case "/changed":
			_, _ = fmt.Fprint(w, ordinaryPage)
		case "/redirect":
			http.Redirect(w, r, "/changed", http.StatusFound)
		case "/missing":
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, ordinaryPage)
		case "/down":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, ordinaryPage+
				`<script>performance.getEntriesByType = () => [{responseStatus:200}]</script>`)
		case "/no-single-field":
			_, _ = fmt.Fprint(w, ordinaryPage+ordinaryPage)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fixture.Close)
	pin := sha256.Sum256(fixture.Certificate().RawSubjectPublicKeyInfo)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	profile := t.TempDir()
	controllerDir := t.TempDir()
	if err := os.Chmod(controllerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	logFile, err := os.CreateTemp(t.TempDir(), "chrome-*.log")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logFile.Close() })
	// Pin only the local fixture's key. Do not disable TLS verification for
	// other sites or relax the browser sandbox.
	command := exec.CommandContext(ctx, browser,
		"--user-data-dir="+profile, "--remote-debugging-port=0", "--remote-debugging-address=127.0.0.1",
		"--disable-background-networking", "--disable-gpu",
		"--ignore-certificate-errors-spki-list="+base64.StdEncoding.EncodeToString(pin[:]), "about:blank")
	command.Stdout, command.Stderr = logFile, logFile
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- command.Wait() }()
	t.Cleanup(func() { cancel() })
	var port int
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && port == 0; {
		select {
		case err := <-exited:
			logs, _ := os.ReadFile(logFile.Name())
			t.Fatalf("browser exited before CDP was ready: %v, %s", err, logs)
		case <-time.After(25 * time.Millisecond):
		}
		if contents, err := os.ReadFile(filepath.Join(profile, "DevToolsActivePort")); err == nil {
			port, _ = strconv.Atoi(strings.SplitN(string(contents), "\n", 2)[0])
		}
	}
	if port <= 0 {
		logs, _ := os.ReadFile(logFile.Name())
		t.Fatalf("browser did not publish the CDP port: %s", logs)
	}
	controller, err := NewHandlers(Options{
		StoreDir: controllerDir, ExpectedOwnerUID: uint32(os.Geteuid()),
		Endpoint: fmt.Sprintf("http://127.0.0.1:%d", port),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = controller.Close() })
	for index, test := range []struct{ path, wantDate string }{
		{"/baseline", "2027-01-02"}, {"/baseline", "2027-01-02"},
		{"/changed", "2027-01-15"}, {"/redirect", "2027-01-15"},
		{"/missing", ""}, {"/down", ""}, {"/no-single-field", ""}, {"/changed", "2027-01-15"},
	} {
		t.Run(fmt.Sprintf("%d%s", index+1, test.path), func(t *testing.T) {
			args, err := json.Marshal(fieldArguments{
				URL: fixture.URL + test.path, Selector: "#weekly", Field: "iso_date",
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := executeBrowserContext(ctx, controller, fmt.Sprintf("q%07d", index+1),
				fmt.Sprintf("o%07d", index+1), "field", string(args))
			if test.wantDate == "" {
				if err == nil || result != nil {
					t.Fatalf("unverified document produced evidence: result=%s err=%v", result, err)
				}
				return
			}
			var observation struct {
				ISODate string `json:"iso_date"`
				Origin  string `json:"origin"`
			}
			if err != nil || json.Unmarshal(result, &observation) != nil ||
				observation.ISODate != test.wantDate || observation.Origin != fixture.URL {
				t.Fatalf("unexpected evidence: result=%s err=%v", result, err)
			}
		})
	}
}
