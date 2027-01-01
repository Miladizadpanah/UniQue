package service

import (
	"path/filepath"
	"testing"

	"github.com/Miladizadpanah/UniQue/v3/internal/database/dbtest"
)

func TestDefaultSettingsAnswerBeforeXrayEverLaunched(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("UQUI_DB_FOLDER", dir)
	t.Setenv("UQUI_BIN_FOLDER", dir)
	dbtest.InitDB(t, filepath.Join(dir, "uq-ui.db"))

	defaults, err := (&SettingService{}).GetDefaultSettings("panel.example")
	if err != nil {
		t.Fatalf("GetDefaultSettings without a generated Xray config: %v", err)
	}
	values, ok := defaults.(map[string]any)
	if !ok {
		t.Fatalf("GetDefaultSettings type = %T, want map[string]any", defaults)
	}
	if got, ok := values["accessLogEnable"].(bool); !ok || got {
		t.Errorf("accessLogEnable = %#v, want false", values["accessLogEnable"])
	}
	if got, ok := values["pageSize"].(int); !ok || got != 25 {
		t.Errorf("pageSize = %#v, want 25", values["pageSize"])
	}
}
