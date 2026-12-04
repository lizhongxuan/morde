package gomobile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/rclone/rclone/fs/config"
)

func TestRcloneRPCUsesLocalBackendAndReportsErrors(t *testing.T) {
	if err := config.SetConfigPath(""); err != nil {
		t.Fatal(err)
	}
	RcloneInitialize()
	defer RcloneFinalize()
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "sample.txt"), []byte("local fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	request, err := json.Marshal(map[string]string{"fs": directory, "remote": ""})
	if err != nil {
		t.Fatal(err)
	}
	result := RcloneRPC("operations/list", string(request))
	if result == nil || result.Status != 200 {
		t.Fatalf("local listing = %#v", result)
	}
	var listing struct {
		List []struct {
			Name string `json:"Name"`
		} `json:"list"`
	}
	if err := json.Unmarshal([]byte(result.Output), &listing); err != nil || len(listing.List) != 1 || listing.List[0].Name != "sample.txt" {
		t.Fatalf("local listing = %#v, %v", listing, err)
	}
	if result := RcloneRPC("operations/list", "{"); result == nil || result.Status != 400 {
		t.Fatalf("malformed RPC = %#v", result)
	}
	if result := RcloneRPC("unknown/method", "{}"); result == nil || result.Status != 404 {
		t.Fatalf("unknown RPC = %#v", result)
	}
}
