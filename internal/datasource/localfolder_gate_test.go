package datasource

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
)

// [local-folder] 二开：非桌面形态不得下发本地目录类型；桌面形态必须保留。
func TestListAvailableConnectorsHonoursLocalFolderGate(t *testing.T) {
	t.Cleanup(func() { SetLocalFolderEnabled(true) })

	SetLocalFolderEnabled(false)
	for _, meta := range ListAvailableConnectors() {
		if meta.Type == types.ConnectorTypeLocalFolder {
			t.Fatal("local_folder must not be advertised when the gate is off")
		}
	}

	SetLocalFolderEnabled(true)
	found := false
	for _, meta := range ListAvailableConnectors() {
		if meta.Type == types.ConnectorTypeLocalFolder {
			found = true
			if meta.AuthType != "none" {
				t.Fatalf("local_folder auth type = %q, want none", meta.AuthType)
			}
		}
	}
	if !found {
		t.Fatal("local_folder must be advertised when the gate is on")
	}
}
