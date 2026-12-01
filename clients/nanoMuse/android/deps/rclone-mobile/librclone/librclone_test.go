package main

import (
	"testing"

	"github.com/rclone/rclone/fs/config"
)

func TestCBridgeHandlesEmptyRPCAndFreesResponse(t *testing.T) {
	if err := config.SetConfigPath(""); err != nil {
		t.Fatal(err)
	}
	MinisRcloneInitialize()
	defer MinisRcloneFinalize()
	output := MinisRcloneRPC(nil, nil, nil)
	if output == nil {
		t.Fatal("empty RPC did not return an allocated response")
	}
	MinisRcloneFreeString(output)
	MinisRcloneFreeString(nil)
}
