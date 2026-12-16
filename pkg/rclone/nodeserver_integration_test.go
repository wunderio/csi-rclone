package rclone

import (
	"io/ioutil"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/net/context"
)

// Runs the real rclone against a local directory. It needs rclone, fusermount3 and /dev/fuse, so it only
// runs when asked to:
//
//	CSI_RCLONE_INTEGRATION=1 go test ./pkg/rclone/ -run Integration
func TestIntegrationPublishWriteUnpublish(t *testing.T) {
	if os.Getenv("CSI_RCLONE_INTEGRATION") == "" {
		t.Skip("set CSI_RCLONE_INTEGRATION=1 to run against the real rclone")
	}

	remoteDir := t.TempDir()
	targetPath := filepath.Join(t.TempDir(), "mount")
	ns := &nodeServer{}

	// A pod's container writes right after NodePublishVolume returns. Repeat, because the race this
	// guards against was lost only now and then. Each round takes some seconds: NodeUnpublishVolume
	// waits for rclone to upload the file.
	for i := 0; i < 5; i++ {
		req := publishRequest(targetPath)
		req.VolumeContext = map[string]string{"remote": "local", "remotePath": remoteDir}
		start := time.Now()
		if _, err := ns.NodePublishVolume(context.Background(), req); err != nil {
			t.Fatalf("round %d: NodePublishVolume failed: %v", i, err)
		}
		t.Logf("round %d: NodePublishVolume took %s", i, time.Since(start))
		if err := ioutil.WriteFile(filepath.Join(targetPath, "written-by-pod"), []byte("x"), 0644); err != nil {
			t.Fatalf("round %d: write failed: %v", i, err)
		}

		if _, err := ns.NodeUnpublishVolume(context.Background(), unpublishRequest(targetPath)); err != nil {
			t.Fatalf("round %d: NodeUnpublishVolume failed: %v", i, err)
		}
		if _, err := os.Stat(targetPath); !os.IsNotExist(err) {
			entries, _ := ioutil.ReadDir(targetPath)
			t.Fatalf("round %d: target path left behind with %d entries (stat: %v)", i, len(entries), err)
		}
		if _, err := os.Stat(filepath.Join(remoteDir, "written-by-pod")); err != nil {
			t.Fatalf("round %d: the write did not reach the remote: %v", i, err)
		}
		os.Remove(filepath.Join(remoteDir, "written-by-pod"))

		// the kubelet's retry after a call it gave up on
		if _, err := ns.NodeUnpublishVolume(context.Background(), unpublishRequest(targetPath)); err != nil {
			t.Fatalf("round %d: second NodeUnpublishVolume failed: %v", i, err)
		}
	}
}
