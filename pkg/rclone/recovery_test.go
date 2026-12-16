package rclone

import (
	"fmt"
	"testing"
	"time"

	"k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
)

func init() {
	recoveryBackoff = wait.Backoff{Duration: time.Millisecond, Factor: 1, Steps: 3}
}

type fakePodAPI struct {
	pods         []v1.Pod
	listErrors   int     // fail this many list calls first
	deleteErrors []error // returned by successive delete calls, nil after that
	deleted      []string
	listCalls    int
	deleteCalls  int
}

func (f *fakePodAPI) listPods(nodeID string) ([]v1.Pod, error) {
	f.listCalls++
	if f.listCalls <= f.listErrors {
		return nil, fmt.Errorf("apiserver unavailable")
	}
	return f.pods, nil
}

func (f *fakePodAPI) deletePod(namespace, name, uid string) error {
	f.deleteCalls++
	if len(f.deleteErrors) > 0 {
		err := f.deleteErrors[0]
		f.deleteErrors = f.deleteErrors[1:]
		if err != nil {
			return err
		}
	}
	f.deleted = append(f.deleted, namespace+"/"+name+"@"+uid)
	return nil
}

func testPod(name, uid string, owned bool) v1.Pod {
	pod := v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name, UID: types.UID(uid)}}
	if owned {
		pod.OwnerReferences = []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "rs"}}
	}
	return pod
}

func TestDeleteStalePods(t *testing.T) {
	api := &fakePodAPI{pods: []v1.Pod{
		testPod("stale", "uid-stale", true),
		testPod("stale-no-owner", "uid-orphan", false),
		testPod("healthy", "uid-healthy", true),
	}}

	deleteStalePods(api, "node", map[string]bool{"uid-stale": true, "uid-orphan": true})

	// Only the owned stale pod is deleted, with its UID as precondition
	if len(api.deleted) != 1 || api.deleted[0] != "ns/stale@uid-stale" {
		t.Fatalf("expected only ns/stale@uid-stale to be deleted, got %v", api.deleted)
	}
}

func TestDeleteStalePodsRetriesList(t *testing.T) {
	api := &fakePodAPI{pods: []v1.Pod{testPod("stale", "uid-stale", true)}, listErrors: 2}

	deleteStalePods(api, "node", map[string]bool{"uid-stale": true})

	if api.listCalls != 3 || len(api.deleted) != 1 {
		t.Fatalf("expected 3 list calls and 1 delete, got %d and %v", api.listCalls, api.deleted)
	}
}

func TestDeleteStalePodsGivesUpOnList(t *testing.T) {
	api := &fakePodAPI{pods: []v1.Pod{testPod("stale", "uid-stale", true)}, listErrors: 100}

	deleteStalePods(api, "node", map[string]bool{"uid-stale": true})

	if api.listCalls != recoveryBackoff.Steps || api.deleteCalls != 0 {
		t.Fatalf("expected %d list calls and no deletes, got %d and %d", recoveryBackoff.Steps, api.listCalls, api.deleteCalls)
	}
}

func TestDeleteStalePodsRetriesDelete(t *testing.T) {
	api := &fakePodAPI{
		pods:         []v1.Pod{testPod("stale", "uid-stale", true)},
		deleteErrors: []error{fmt.Errorf("apiserver unavailable")},
	}

	deleteStalePods(api, "node", map[string]bool{"uid-stale": true})

	if api.deleteCalls != 2 || len(api.deleted) != 1 {
		t.Fatalf("expected 2 delete calls and 1 delete, got %d and %v", api.deleteCalls, api.deleted)
	}
}

func TestDeleteStalePodsDoesNotRetryReplacedOrGonePods(t *testing.T) {
	// Conflict is what the apiserver answers when the UID precondition fails, i.e. the pod was replaced
	for _, err := range []error{
		errors.NewConflict(v1.Resource("pods"), "stale", fmt.Errorf("UID precondition failed")),
		errors.NewNotFound(v1.Resource("pods"), "stale"),
	} {
		api := &fakePodAPI{
			pods:         []v1.Pod{testPod("stale", "uid-stale", true)},
			deleteErrors: []error{err},
		}

		deleteStalePods(api, "node", map[string]bool{"uid-stale": true})

		if api.deleteCalls != 1 {
			t.Errorf("%v: expected a single delete call, got %d", err, api.deleteCalls)
		}
	}
}
