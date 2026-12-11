package xray

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/config"
	"github.com/mhsanaei/3x-ui/v2/util/json_util"
)

func TestValidateConfigAsksACoreThatIsNotThere(t *testing.T) {
	// With no binary to ask there is nothing to be wrong with, and blocking the
	// restart for that would leave a working install coreless.
	t.Setenv("VPNUI_BIN_FOLDER", filepath.Join(t.TempDir(), "missing"))
	if err := ValidateConfig(&Config{LogConfig: json_util.RawMessage("{}")}); err != nil {
		t.Fatalf("ValidateConfig with no binary = %v, want nil", err)
	}
}

func TestValidateConfigAcceptsACoreThatSaysOK(t *testing.T) {
	if !unixOnly() {
		t.Skip("fake-core script is a shell file; runs only where /bin/sh is available")
	}
	dir := writeFakeCore(t, "fake-core-ok", 0)
	t.Setenv("VPNUI_BIN_FOLDER", dir)
	if err := ValidateConfig(&Config{LogConfig: json_util.RawMessage("{}")}); err != nil {
		t.Fatalf("ValidateConfig over an accepting core = %v, want nil", err)
	}
}

func TestValidateConfigFailsOnARejectedConfiguration(t *testing.T) {
	if !unixOnly() {
		t.Skip("fake-core script is a shell file; runs only where /bin/sh is available")
	}
	dir := writeFakeCore(t, "fake-core-bad", 1)
	t.Setenv("VPNUI_BIN_FOLDER", dir)
	err := ValidateConfig(&Config{LogConfig: json_util.RawMessage("{}")})
	if err == nil {
		t.Fatal("ValidateConfig over a core that exits 1 = nil, want an error")
	}
	// The fake core's "Failed to start:" line must surface, not a generic
	// "rejected".
	if got := err.Error(); got != "Failed to start: fake-core rejected tag inbound-1" {
		t.Errorf("ValidateConfig error = %q, want the core's Failed line", got)
	}
}

// unixOnly reports whether the fake-core shell script can run here.
func unixOnly() bool {
	return runtime.GOOS != "windows"
}

// coreRejectedConfig keeps the line that says what is wrong and drops the core's
// banner. The operator's answer has to name the culprit, not the build.
func TestCoreRejectedConfigReducesToTheMeaningfulLine(t *testing.T) {
	out := `Xray 26.4.17 (Xray, Penetrates Everything.) Custom
A unified platform for anti-censorship.
Failed to start: main: failed to load config files: [/tmp/config-preflight-1.json] > infra/conf: failed to build inbound config with tag inbound-19999 > TLS settings with no certificate
`
	got := coreRejectedConfig(out)
	want := "Failed to start: main: failed to load config files: [/tmp/config-preflight-1.json] > infra/conf: failed to build inbound config with tag inbound-19999 > TLS settings with no certificate"
	if got != want {
		t.Errorf("coreRejectedConfig = %q, want %q", got, want)
	}
}

func TestCoreRejectedConfigFallsBackWhenTheCoreSaysNothing(t *testing.T) {
	if got := coreRejectedConfig("Xray 26.4.17\nA unified platform for anti-censorship.\n"); got != "the core rejected the generated configuration" {
		t.Errorf("empty core report = %q", got)
	}
}

// writeFakeCore stands in for the core: the same `-test -c <file>` contract,
// and an exit code the caller chose. Written per-arch so the test is honest on
// amd64 (CI) and skipped rather than lying on windows (where Process.Start is
// Windows-only anyway).
func writeFakeCore(t *testing.T, name string, exitCode int) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(dir, 0o770); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, GetBinaryName())
	// On success (exit 0) the fake core says the config is fine, which -test
	// surfaces as "Configuration OK." The operator-facing summary keeps it. On
	// failure (exit 1) it prints the real core's shape: a "Failed to start:"
	// line, which is what coreRejectedConfig keeps.
	var script string
	if exitCode == 0 {
		script = "#!/bin/sh\ncat >/dev/null\necho \"Xray 26.4.17 (Xray, Penetrates Everything.) Custom\"\necho \"Configuration OK.\"\nexit 0\n"
	} else {
		script = "#!/bin/sh\ncat >/dev/null\necho \"Xray 26.4.17 (Xray, Penetrates Everything.) Custom\"\necho \"Failed to start: fake-core rejected tag inbound-1\"\nexit 1\n"
	}
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// GetBinFolderPath is what ValidateConfig reads, not the process's folder.
	t.Setenv("VPNUI_BIN_FOLDER", dir)
	return dir
}

// TestValidateConfigWritesAndRemovesItsTempFile pins the cleanup: the preflight
// file lives in the bin folder beside the live config and must not linger.
func TestValidateConfigWritesAndRemovesItsTempFile(t *testing.T) {
	if !unixOnly() {
		t.Skip("fake-core script is a shell file; runs only where /bin/sh is available")
	}
	writeFakeCore(t, "fake-core-ok", 0)
	if err := ValidateConfig(&Config{LogConfig: json_util.RawMessage("{}")}); err != nil {
		t.Fatalf("ValidateConfig = %v", err)
	}
	entries, err := os.ReadDir(config.GetBinFolderPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if filepath.Base(e.Name()) != GetBinaryName() && !e.IsDir() {
			t.Errorf("preflight left %s behind", e.Name())
		}
	}
}
