package contract

import "testing"

func TestTrustedGoEnvironmentAndVersionDigestsStayStable(t *testing.T) {
	const environment = "5706a3c28b708335be959b48558c011fb62320b71432122cc6c489a5e30bd1f8"
	const version = "go version go1.27.1 linux/arm64"
	const toolchain = "f75855e437cbbda677d27d5ab2cac3afbcdd192f77e1987a00f75203e9e28f31"
	if got := TrustedGoEnvironmentSHA256(); got != environment {
		t.Fatalf("environment contract digest = %s, want %s", got, environment)
	}
	if got := TrustedGoToolchainSHA256(version); got != toolchain {
		t.Fatalf("toolchain version digest = %s, want %s", got, toolchain)
	}
	if TrustedGoToolchainSHA256("go version go1.27.2 linux/arm64") == toolchain {
		t.Fatal("different reported toolchain versions have the same digest")
	}
	entries := TrustedGoEnvironment()
	entries[0].Value = "modified"
	if TrustedGoEnvironment()[0].Value != "/home/gem" || TrustedGoEnvironmentSHA256() != environment {
		t.Fatal("a caller changed the shared environment contract")
	}
}
