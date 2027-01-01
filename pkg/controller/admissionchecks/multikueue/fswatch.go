/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package multikueue

import (
	"context"
	"errors"
	"path"
	"sync"

	"github.com/fsnotify/fsnotify"
	"k8s.io/utils/set"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
)

const (
	// kubeletVolumeDataLink is the symlink kubelet atomically replaces when
	// rotating mounted Secret or ConfigMap volumes.
	kubeletVolumeDataLink = "..data"
)

var (
	errNotStarted = errors.New("not started")
)

type KubeConfigFSWatcher struct {
	watcher       *fsnotify.Watcher
	ready         chan struct{}
	lock          sync.RWMutex
	clusterToFile map[string]string
	// a single file can be potentially used by multiple clusters
	fileToClusters   map[string]set.Set[string]
	parentDirToFiles map[string]set.Set[string]
	reconcile        chan event.GenericEvent
}

var _ manager.Runnable = (*KubeConfigFSWatcher)(nil)

func newKubeConfigFSWatcher() *KubeConfigFSWatcher {
	return &KubeConfigFSWatcher{
		ready:            make(chan struct{}),
		clusterToFile:    map[string]string{},
		fileToClusters:   map[string]set.Set[string]{},
		parentDirToFiles: map[string]set.Set[string]{},
		reconcile:        make(chan event.GenericEvent),
	}
}

func (w *KubeConfigFSWatcher) Start(ctx context.Context) error {
	w.lock.Lock()
	var err error
	w.watcher, err = fsnotify.NewWatcher()
	w.lock.Unlock()
	if err != nil {
		return err
	}
	close(w.ready)

	log := ctrl.LoggerFrom(ctx).WithName("kubeconfig-fs-watcher")
	defer func() {
		err := w.watcher.Close()
		if err != nil {
			log.Error(err, "Failed to close the kubeconfig FS watcher")
		}
	}()
	watchedEvents := fsnotify.Write | fsnotify.Create | fsnotify.Remove | fsnotify.Rename
	for {
		select {
		case ev := <-w.watcher.Events:
			log.V(5).Info("Got event", "path", ev.Name, "op", ev.Op)
			switch {
			case (ev.Op & watchedEvents) != 0:
				w.notifyPathWrite(ctx, ev.Name)
			default:
				log.V(5).Info("Ignoring event", "path", ev.Name, "op", ev.Op)
			}
		case err := <-w.watcher.Errors:
			log.Error(err, "Kubeconfig FS watcher reported an error")
		case <-ctx.Done():
			log.V(1).Info("Stopped the kubeconfig FS watcher")
			return nil
		}
	}
}

func (w *KubeConfigFSWatcher) clustersForPath(p string) []string {
	w.lock.RLock()
	defer w.lock.RUnlock()
	if path.Base(p) == kubeletVolumeDataLink {
		clusters := set.New[string]()
		for filePath := range w.parentDirToFiles[path.Dir(p)] {
			clusters.Insert(w.fileToClusters[filePath].UnsortedList()...)
		}
		return clusters.UnsortedList()
	}
	return w.fileToClusters[p].UnsortedList()
}

func (w *KubeConfigFSWatcher) notifyPathWrite(ctx context.Context, path string) {
	for _, c := range w.clustersForPath(path) {
		select {
		case w.reconcile <- event.GenericEvent{Object: &kueue.MultiKueueCluster{Name: c}}:
		case <-ctx.Done():
			return
		}
	}
}

func (w *KubeConfigFSWatcher) getClusterPath(cluster string) (string, bool) {
	w.lock.RLock()
	defer w.lock.RUnlock()
	path, found := w.clusterToFile[cluster]
	return path, found
}

func (w *KubeConfigFSWatcher) set(cluster, kcPath string) error {
	w.lock.Lock()
	defer w.lock.Unlock()

	dir := path.Dir(kcPath)
	if _, found := w.parentDirToFiles[dir]; !found {
		if err := w.watcher.Add(dir); err != nil {
			return err
		}
	}

	w.clusterToFile[cluster] = kcPath
	if _, found := w.fileToClusters[kcPath]; found {
		w.fileToClusters[kcPath].Insert(cluster)
	} else {
		w.fileToClusters[kcPath] = set.New(cluster)
	}
	if _, found := w.parentDirToFiles[dir]; found {
		w.parentDirToFiles[dir].Insert(kcPath)
	} else {
		w.parentDirToFiles[dir] = set.New(kcPath)
	}
	return nil
}

func (w *KubeConfigFSWatcher) remove(cluster string) {
	w.lock.Lock()
	defer w.lock.Unlock()

	kcPath := w.clusterToFile[cluster]
	dir := path.Dir(kcPath)

	fileRemoved := false
	if s, found := w.fileToClusters[kcPath]; found {
		s.Delete(cluster)
		if s.Len() == 0 {
			delete(w.fileToClusters, kcPath)
			fileRemoved = true
		}
	}

	if fileRemoved {
		if s, found := w.parentDirToFiles[dir]; found {
			s.Delete(kcPath)
			if s.Len() == 0 {
				delete(w.parentDirToFiles, dir)
			}
		}
	}
	delete(w.clusterToFile, cluster)
}

func (w *KubeConfigFSWatcher) cleanOldWatchDirs() error {
	w.lock.RLock()
	defer w.lock.RUnlock()

	var errs []error
	for _, dir := range w.watcher.WatchList() {
		if _, found := w.parentDirToFiles[dir]; !found {
			if err := w.watcher.Remove(dir); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (w *KubeConfigFSWatcher) Started() bool {
	select {
	case <-w.ready:
		return true
	default:
		return false
	}
}

func (w *KubeConfigFSWatcher) AddOrUpdate(cluster, path string) error {
	if !w.Started() {
		return errNotStarted
	}
	cPath, found := w.getClusterPath(cluster)
	if found && path == cPath {
		return nil
	}

	if found {
		w.remove(cluster)
	}

	if err := w.set(cluster, path); err != nil {
		return err
	}

	return w.cleanOldWatchDirs()
}

func (w *KubeConfigFSWatcher) Remove(cluster string) error {
	if !w.Started() {
		return errNotStarted
	}
	_, found := w.getClusterPath(cluster)
	if !found {
		return nil
	}
	w.remove(cluster)
	return w.cleanOldWatchDirs()
}
