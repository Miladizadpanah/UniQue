package tunnel

import (
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// A server engine that fails to bind used to leave its handle in the
// manager's running map: every later StartOne was a no-op, the row stayed
// down/stalled with an empty lastError, and nothing restarted it. This fails
// on the old code (IsRunning still true) and pins the fix: the handle is
// removed and the concrete bind error is left on the row.
func TestStartFailureClearsHandleAndReportsError(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	// Occupy the port so the tunnel's listener bind must fail.
	blocked, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy port: %v", err)
	}
	defer blocked.Close()
	port := blocked.Addr().(*net.TCPAddr).Port

	row := model.TunnelPair{
		Id:        9090,
		Name:      "busy-port",
		Role:      model.TunnelRoleServer,
		Transport: model.TunnelTransportTCP,
		ServerAddr: model.TunnelAddr{
			Host: "127.0.0.1",
			Port: port,
		},
		Token:  strings.Repeat("ab", 32),
		Enable: true,
	}
	if err := database.GetDB().Create(&row).Error; err != nil {
		t.Fatalf("create row: %v", err)
	}

	mgr := NewManager()
	if err := mgr.StartOne(&row); err == nil {
		t.Fatal("StartOne = nil, want the bind error on a busy port")
	}
	if _, busy := mgr.IsRunning(9090); busy {
		t.Fatal("the dead handle is still registered; a later start would be a no-op")
	}
	var got model.TunnelPair
	if err := database.GetDB().Where("id = ?", 9090).First(&got).Error; err != nil {
		t.Fatalf("read row: %v", err)
	}
	if got.Status != model.TunnelError {
		t.Errorf("status = %q, want %q", got.Status, model.TunnelError)
	}
	if got.LastError == "" {
		t.Error("lastError is empty; the dashboard must show why the tunnel did not start")
	}
}
