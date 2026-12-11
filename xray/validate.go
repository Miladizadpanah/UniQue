package xray

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/config"
	"github.com/mhsanaei/3x-ui/v2/util/common"
)

// ValidateConfig asks the bundled core itself whether a configuration is one
// it will run, BEFORE anything is stopped on the basis of it.
//
// This exists because of the failure the operator sees as "I added an inbound
// and everything stopped working". RestartXray used to stop the RUNNING core
// and only then start the new one: a config the core refuses — an unknown
// transport, a TLS layer with no certificate, an invalid hysteria version, a
// duplicate tag — left the box with no core at all, and every inbound on it,
// live or not, went dark until somebody undid the change by hand. The health
// job then reported the error state forever, because it retried the same bad
// config.
//
// `-test` is the core's own answer: it parses and builds the whole graph and
// binds nothing, so it runs harmlessly beside the core that is still serving.
// It is not a substitute for the port checks (a bind conflict only shows up at
// runtime), and it is deliberately skipped when there is no binary to ask:
// validating nothing must not block starting.

// xrayTestTimeout bounds the core's parse. A config the core cannot finish in
// this window is one the panel would have hung on; the answer either way is the
// same refusal.
const xrayTestTimeout = 30 * time.Second

func ValidateConfig(xrayConfig *Config) error {
	if xrayConfig == nil {
		return nil
	}
	binPath := GetBinaryPath()
	if _, err := os.Stat(binPath); err != nil {
		// No core on disk to ask. Nothing here can prove the config good or bad,
		// and failing the restart for that would leave a working install coreless.
		return nil
	}

	data, err := json.MarshalIndent(xrayConfig, "", "  ")
	if err != nil {
		return common.NewErrorf("generated configuration is not valid JSON: %v", err)
	}

	binFolder := config.GetBinFolderPath()
	if err := os.MkdirAll(binFolder, 0o770); err != nil {
		// Not fatal in itself, but CreateTemp needs the folder.
		return common.NewErrorf("cannot write the preflight configuration file: %v", err)
	}
	f, err := os.CreateTemp(binFolder, "config-preflight-*.json")
	if err != nil {
		return common.NewErrorf("cannot write the preflight configuration file: %v", err)
	}
	tmpPath := f.Name()
	defer os.Remove(tmpPath)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return common.NewErrorf("cannot write the preflight configuration file: %v", err)
	}
	f.Close()

	ctx, cancel := context.WithTimeout(context.Background(), xrayTestTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath, "-test", "-c", tmpPath)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	runErr := cmd.Run()
	if runErr == nil {
		return nil
	}
	return errors.New(coreRejectedConfig(out.String()))
}

// coreRejectedConfig reduces the core's own report to the lines that say what
// was wrong: the banner, the version line and "Configuration OK" carry nothing.
// The full core text names the tag and the chain (infra/conf: failed to build
// inbound config with tag X > ...), which is exactly the line the operator
// needs in the panel, so it is kept — trimmed of the temp file path, which is
// ours and means nothing to them.
func coreRejectedConfig(out string) string {
	kept := make([]string, 0, 3)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !strings.Contains(line, "Failed") && !strings.Contains(line, "failed") && !strings.Contains(line, "nvalid") {
			continue
		}
		if strings.HasPrefix(line, "Configuration") {
			continue
		}
		kept = append(kept, line)
	}
	if len(kept) == 0 {
		return "the core rejected the generated configuration"
	}
	text := strings.Join(kept, " | ")
	// One screen, not ten: the panel shows this at the top of the form.
	if len(text) > 600 {
		text = text[:600] + "…"
	}
	return text
}
