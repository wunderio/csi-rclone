package rclone

import (
	"os"
	"regexp"
	"time"

	"github.com/golang/glog"
	"k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/pkg/util/mount"
)

// Matches kubelet CSI volume target paths, i.e. /var/lib/kubelet/pods/<podUID>/volumes/kubernetes.io~csi/<pv>/mount
var podVolumePathRegexp = regexp.MustCompile(`/pods/([^/]+)/volumes/kubernetes\.io~csi/[^/]+/mount$`)

// Retries for kubernetes API calls during recovery, about a minute in total
var recoveryBackoff = wait.Backoff{
	Duration: 2 * time.Second,
	Factor:   2,
	Steps:    6,
}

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

	var clientset kubernetes.Interface
	err = wait.ExponentialBackoff(recoveryBackoff, func() (bool, error) {
		c, err := GetK8sClient()
		if err != nil {
			glog.Warningf("Stale mount recovery: can't create kubernetes client, retrying: %v", err)
			return false, nil
		}
		clientset = c
		return true, nil
	})
	if err != nil {
		glog.Errorf("Stale mount recovery: giving up, no kubernetes client. Pods with stale rclone volumes need a manual restart")
		return
	}

	deleteStalePods(k8sPodAPI{clientset}, nodeID, stalePodUIDs)
}

// podAPI is the part of the kubernetes API the recovery needs, so it can be faked in tests
type podAPI interface {
	listPods(nodeID string) ([]v1.Pod, error)
	// deletePod deletes the pod only if it still has the given UID
	deletePod(namespace, name, uid string) error
}

type k8sPodAPI struct {
	clientset kubernetes.Interface
}

func (k k8sPodAPI) listPods(nodeID string) ([]v1.Pod, error) {
	pods, err := k.clientset.CoreV1().Pods("").List(metav1.ListOptions{
		FieldSelector: "spec.nodeName=" + nodeID,
	})
	if err != nil {
		return nil, err
	}
	return pods.Items, nil
}

func (k k8sPodAPI) deletePod(namespace, name, uid string) error {
	// The UID precondition keeps a replacement pod with the same name (e.g. StatefulSet) from being deleted
	return k.clientset.CoreV1().Pods(namespace).Delete(name, metav1.NewPreconditionDeleteOptions(uid))
}

// deleteStalePods deletes the pods on this node whose UIDs are in stalePodUIDs.
// Pods without an owner would not be recreated, so they are only logged.
func deleteStalePods(api podAPI, nodeID string, stalePodUIDs map[string]bool) {
	var stalePods []v1.Pod
	err := wait.ExponentialBackoff(recoveryBackoff, func() (bool, error) {
		pods, err := api.listPods(nodeID)
		if err != nil {
			glog.Warningf("Stale mount recovery: can't list pods on node %s, retrying: %v", nodeID, err)
			return false, nil
		}
		stalePods = nil
		for _, pod := range pods {
			if !stalePodUIDs[string(pod.UID)] {
				continue
			}
			if len(pod.OwnerReferences) == 0 {
				glog.Warningf("Stale mount recovery: pod %s/%s has stale rclone volumes but no owner, not deleting it", pod.Namespace, pod.Name)
				continue
			}
			stalePods = append(stalePods, pod)
		}
		return true, nil
	})
	if err != nil {
		glog.Errorf("Stale mount recovery: giving up listing pods on node %s. Pods with stale rclone volumes need a manual restart", nodeID)
		return
	}

	for _, pod := range stalePods {
		glog.Warningf("Stale mount recovery: deleting pod %s/%s with stale rclone volumes", pod.Namespace, pod.Name)
		err := wait.ExponentialBackoff(recoveryBackoff, func() (bool, error) {
			err := api.deletePod(pod.Namespace, pod.Name, string(pod.UID))
			// Conflict means the UID precondition failed, the pod was already replaced
			if err == nil || errors.IsNotFound(err) || errors.IsConflict(err) {
				return true, nil
			}
			glog.Warningf("Stale mount recovery: deleting pod %s/%s failed, retrying: %v", pod.Namespace, pod.Name, err)
			return false, nil
		})
		if err != nil {
			glog.Errorf("Stale mount recovery: giving up deleting pod %s/%s, it needs a manual restart", pod.Namespace, pod.Name)
		}
	}
}
