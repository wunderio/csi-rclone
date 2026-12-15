package rclone

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/net/context"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func publishRequest(targetPath string) *csi.NodePublishVolumeRequest {
	return &csi.NodePublishVolumeRequest{
		VolumeId:   "test-volume",
		TargetPath: targetPath,
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
		},
		VolumeContext: map[string]string{"remote": "local", "remotePath": "/tmp"},
	}
}

func unpublishRequest(targetPath string) *csi.NodeUnpublishVolumeRequest {
	return &csi.NodeUnpublishVolumeRequest{VolumeId: "test-volume", TargetPath: targetPath}
}

// stubMount replaces the rclone start, the mount point check and the rclone stop for one test.
func stubMount(t *testing.T, start func(targetPath string) (int, error), mounted func(string) (bool, error), stop func(int, string)) {
	origStart, origMounted, origStop := startRclone, isMountPoint, stopRclone
	origTimeout, origInterval := mountWaitTimeout, mountWaitInterval
	startRclone = func(remote, remotePath, targetPath, configData string, flags map[string]string) (int, error) {
		return start(targetPath)
	}
	isMountPoint = mounted
	stopRclone = stop
	mountWaitInterval = 5 * time.Millisecond
	t.Cleanup(func() {
		startRclone, isMountPoint, stopRclone = origStart, origMounted, origStop
		mountWaitTimeout, mountWaitInterval = origTimeout, origInterval
	})
}

// The kubelet starts the pod's containers as soon as NodePublishVolume returns, and a container
// started before the FUSE mount exists writes into the bare target directory for the rest of its life.
func TestNodePublishVolumeReturnsOnlyOnceMounted(t *testing.T) {
	targetPath := filepath.Join(t.TempDir(), "mount")
	var mounted int32

	stubMount(t,
		func(string) (int, error) {
			// like "rclone mount --daemon --daemon-wait=0": returns at once, mounts later
			time.AfterFunc(200*time.Millisecond, func() { atomic.StoreInt32(&mounted, 1) })
			return 5572, nil
		},
		func(string) (bool, error) { return atomic.LoadInt32(&mounted) == 1, nil },
		func(int, string) { t.Error("rclone must not be stopped when the mount appears") },
	)

	ns := &nodeServer{}
	if _, err := ns.NodePublishVolume(context.Background(), publishRequest(targetPath)); err != nil {
		t.Fatalf("NodePublishVolume failed: %v", err)
	}
	if atomic.LoadInt32(&mounted) != 1 {
		t.Fatal("NodePublishVolume returned before the target path was a mount point")
	}
	if port := ns.getMountContext(targetPath).rcPort; port != 5572 {
		t.Errorf("rc port of the mount not kept: got %d", port)
	}
}

func TestNodePublishVolumeFailsAndStopsRcloneWhenMountNeverAppears(t *testing.T) {
	targetPath := filepath.Join(t.TempDir(), "mount")
	stoppedPort, stoppedPath := 0, ""

	stubMount(t,
		func(string) (int, error) { return 5573, nil },
		func(string) (bool, error) { return false, nil },
		func(port int, path string) { stoppedPort, stoppedPath = port, path },
	)
	mountWaitTimeout = 50 * time.Millisecond

	ns := &nodeServer{}
	_, err := ns.NodePublishVolume(context.Background(), publishRequest(targetPath))
	if status.Code(err) != codes.Internal {
		t.Fatalf("expected Internal, got %v", err)
	}
	if stoppedPort != 5573 || stoppedPath != targetPath {
		t.Errorf("the rclone daemon was not stopped: port %d path %q", stoppedPort, stoppedPath)
	}
	if port := ns.getMountContext(targetPath).rcPort; port != 0 {
		t.Errorf("mount context kept for a failed mount: rc port %d", port)
	}
	// the failed call must not block the kubelet's retry
	if !ns.tryLockTarget(targetPath) {
		t.Error("target path still locked after a failed NodePublishVolume")
	}
}

func TestNodePublishVolumeGivesUpWhenCallerDoes(t *testing.T) {
	targetPath := filepath.Join(t.TempDir(), "mount")
	stopped := false

	stubMount(t,
		func(string) (int, error) { return 5574, nil },
		func(string) (bool, error) { return false, nil },
		func(int, string) { stopped = true },
	)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	ns := &nodeServer{}
	start := time.Now()
	if _, err := ns.NodePublishVolume(ctx, publishRequest(targetPath)); err == nil {
		t.Fatal("expected an error when the caller's deadline passes before the mount appears")
	}
	if time.Since(start) > 5*time.Second {
		t.Error("NodePublishVolume kept waiting after the caller gave up")
	}
	if !stopped {
		t.Error("the rclone daemon was not stopped")
	}
}

func TestNodePublishVolumeAbortsWhileTargetIsBusy(t *testing.T) {
	targetPath := filepath.Join(t.TempDir(), "mount")
	stubMount(t,
		func(string) (int, error) {
			t.Error("a second rclone was started for a busy target path")
			return 0, nil
		},
		func(string) (bool, error) { return true, nil },
		func(int, string) {},
	)

	ns := &nodeServer{}
	if !ns.tryLockTarget(targetPath) {
		t.Fatal("could not lock a fresh target path")
	}
	_, err := ns.NodePublishVolume(context.Background(), publishRequest(targetPath))
	if status.Code(err) != codes.Aborted {
		t.Fatalf("expected Aborted, got %v", err)
	}
}

// An earlier NodeUnpublishVolume call that outlived the kubelet's deadline removes the target path
// when it finishes. The retry must then succeed, or the kubelet never forgets the volume.
func TestNodeUnpublishVolumeSucceedsWhenTargetPathIsGone(t *testing.T) {
	targetPath := filepath.Join(t.TempDir(), "mount")

	ns := &nodeServer{}
	if _, err := ns.NodeUnpublishVolume(context.Background(), unpublishRequest(targetPath)); err != nil {
		t.Fatalf("NodeUnpublishVolume of a missing target path failed: %v", err)
	}
}

func TestNodeUnpublishVolumeSucceedsWhenNotMounted(t *testing.T) {
	targetPath := filepath.Join(t.TempDir(), "mount")
	if err := os.Mkdir(targetPath, 0750); err != nil {
		t.Fatal(err)
	}

	ns := &nodeServer{}
	if _, err := ns.NodeUnpublishVolume(context.Background(), unpublishRequest(targetPath)); err != nil {
		t.Fatalf("NodeUnpublishVolume of an unmounted target path failed: %v", err)
	}
}

func TestNodeUnpublishVolumeAbortsWhileTargetIsBusy(t *testing.T) {
	targetPath := filepath.Join(t.TempDir(), "mount")

	ns := &nodeServer{}
	if !ns.tryLockTarget(targetPath) {
		t.Fatal("could not lock a fresh target path")
	}
	_, err := ns.NodeUnpublishVolume(context.Background(), unpublishRequest(targetPath))
	if status.Code(err) != codes.Aborted {
		t.Fatalf("expected Aborted, got %v", err)
	}

	ns.unlockTarget(targetPath)
	if _, err := ns.NodeUnpublishVolume(context.Background(), unpublishRequest(targetPath)); err != nil {
		t.Fatalf("NodeUnpublishVolume failed after the first call finished: %v", err)
	}
}
