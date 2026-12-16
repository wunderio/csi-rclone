package rclone

import (
	"os"
	"regexp"

	"github.com/golang/glog"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kubernetes/pkg/util/mount"
)

// Matches kubelet CSI volume target paths, i.e. /var/lib/kubelet/pods/<podUID>/volumes/kubernetes.io~csi/<pv>/mount
var podVolumePathRegexp = regexp.MustCompile(`/pods/([^/]+)/volumes/kubernetes\.io~csi/[^/]+/mount$`)

// recoverStaleMounts handles rclone mounts left behind by a previous plugin instance.
// rclone processes run inside the plugin container and die with it, so after a plugin restart
// these mounts are dead ("transport endpoint is not connected") and workloads get I/O errors.
// Kubelet does not republish volumes of running pods, so we unmount the stale mounts and delete
// the affected pods to let their controllers recreate them with fresh mounts.
func recoverStaleMounts(nodeID string) {
	m := mount.New("")

	mountPoints, err := m.List()
	if err != nil {
		glog.Errorf("Stale mount recovery: can't list mounts: %v", err)
		return
	}

	stalePodUIDs := map[string]bool{}
	for _, mp := range mountPoints {
		if mp.Type != "fuse.rclone" {
			continue
		}

		// Only touch mounts that are actually broken
		if _, err := os.Stat(mp.Path); !mount.IsCorruptedMnt(err) {
			continue
		}

		glog.Warningf("Stale mount recovery: unmounting stale rclone mount %s", mp.Path)
		if err := m.Unmount(mp.Path); err != nil {
			glog.Errorf("Stale mount recovery: unmount %s failed: %v", mp.Path, err)
		}

		if match := podVolumePathRegexp.FindStringSubmatch(mp.Path); match != nil {
			stalePodUIDs[match[1]] = true
		}
	}

	if len(stalePodUIDs) == 0 {
		return
	}

	clientset, err := GetK8sClient()
	if err != nil {
		glog.Errorf("Stale mount recovery: can't create kubernetes client: %v", err)
		return
	}

	pods, err := clientset.CoreV1().Pods("").List(metav1.ListOptions{
		FieldSelector: "spec.nodeName=" + nodeID,
	})
	if err != nil {
		glog.Errorf("Stale mount recovery: can't list pods on node %s: %v", nodeID, err)
		return
	}

	for _, pod := range pods.Items {
		if !stalePodUIDs[string(pod.UID)] {
			continue
		}

		// Pods without a controller would not be recreated, leave them to the operator
		if len(pod.OwnerReferences) == 0 {
			glog.Warningf("Stale mount recovery: pod %s/%s has stale rclone volumes but no owner, not deleting it", pod.Namespace, pod.Name)
			continue
		}

		glog.Warningf("Stale mount recovery: deleting pod %s/%s with stale rclone volumes", pod.Namespace, pod.Name)
		if err := clientset.CoreV1().Pods(pod.Namespace).Delete(pod.Name, &metav1.DeleteOptions{}); err != nil {
			glog.Errorf("Stale mount recovery: deleting pod %s/%s failed: %v", pod.Namespace, pod.Name, err)
		}
	}
}
