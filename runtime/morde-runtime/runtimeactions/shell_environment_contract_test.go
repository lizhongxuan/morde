//go:build linux

package runtimeactions

import (
	"testing"

	"morde-runtime/contract"
)

func TestTrustedGoRunnerWireDigestsStayStable(t *testing.T) {
	const environment = "5706a3c28b708335be959b48558c011fb62320b71432122cc6c489a5e30bd1f8"
	const version = "go version go1.27.1 linux/arm64"
	const toolchain = "f75855e437cbbda677d27d5ab2cac3afbcdd192f77e1987a00f75203e9e28f31"
	if got := contract.TrustedGoEnvironmentSHA256(); got != environment {
		t.Fatalf("environment contract digest changed: got %s want %s", got, environment)
	}
	if got := contract.TrustedGoToolchainSHA256(version); got != toolchain {
		t.Fatalf("toolchain version digest changed: got %s want %s", got, toolchain)
	}
}

func TestTrustedGoRunnerAppliesSharedEnvironment(t *testing.T) {
	const cwd = "/home/gem/workspace/w1234567"
	entries := contract.TrustedGoEnvironment()
	args := appendTrustedGoEnvironment(nil, cwd)
	if len(args) != len(entries)*3 {
		t.Fatalf("unexpected environment argument count %d", len(args))
	}
	for index, entry := range entries {
		value := entry.Value
		if entry.Name == "PWD" {
			value = cwd
		}
		if args[index*3] != "--setenv" || args[index*3+1] != entry.Name || args[index*3+2] != value {
			t.Fatalf("environment %s does not match its contract", entry.Name)
		}
	}
}
