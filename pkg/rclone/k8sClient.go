package rclone

import (
	"sync"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

var (
	clientset   *kubernetes.Clientset
	clientsetMu sync.Mutex
)

// GetK8sClient returns a shared in-cluster client. It's called concurrently from gRPC handlers
// and the stale mount recovery, so creation is guarded. A failed attempt is not cached.
func GetK8sClient() (*kubernetes.Clientset, error) {
	clientsetMu.Lock()
	defer clientsetMu.Unlock()

	if clientset != nil {
		return clientset, nil
	}

	config, e := rest.InClusterConfig()
	if e != nil {
		return nil, e
	}

	c, e := kubernetes.NewForConfig(config)
	if e != nil {
		return nil, e
	}
	clientset = c
	return clientset, nil
}
