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
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"k8s.io/utils/set"
	ctrl "sigs.k8s.io/controller-runtime"

	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
)

func TestFSWatch(t *testing.T) {
	cases := map[string]struct {
		skipOnDarwin bool
		prepareFnc   func(basePath string) error
		clusters     map[string]string
		opFnc        func(basePath string) error

		wantEventsForClusters set.Set[string]
	}{
		"empty": {},
		"single cluster existing file": {
			prepareFnc: func(basePath string) error {
				return os.WriteFile(filepath.Join(basePath, "c1.kubeconfig"), []byte("123"), 0666)
			},
			clusters: map[string]string{
				"c1": "c1.kubeconfig",
			},
			opFnc: func(basePath string) error {
				return os.WriteFile(filepath.Join(basePath, "c1.kubeconfig"), []byte("123456"), 0666)
			},
			wantEventsForClusters: set.New("c1"),
		},
		"single cluster missing file": {
			clusters: map[string]string{
				"c1": "c1.kubeconfig",
			},
			opFnc: func(basePath string) error {
				return os.WriteFile(filepath.Join(basePath, "c1.kubeconfig"), []byte("123456"), 0666)
			},
			wantEventsForClusters: set.New("c1"),
		},
		"single existing file deleted": {
			prepareFnc: func(basePath string) error {
				return os.WriteFile(filepath.Join(basePath, "c1.kubeconfig"), []byte("123"), 0666)
			},
			clusters: map[string]string{
				"c1": "c1.kubeconfig",
			},
			opFnc: func(basePath string) error {
				return os.Remove(filepath.Join(basePath, "c1.kubeconfig"))
			},
			wantEventsForClusters: set.New("c1"),
		},
		"single cluster file rename to": {
			prepareFnc: func(basePath string) error {
				return os.WriteFile(filepath.Join(basePath, "c1.kubeconfig.old"), []byte("123"), 0666)
			},
			clusters: map[string]string{
				"c1": "c1.kubeconfig",
			},
			opFnc: func(basePath string) error {
				return os.Rename(filepath.Join(basePath, "c1.kubeconfig.old"), filepath.Join(basePath, "c1.kubeconfig"))
			},
			wantEventsForClusters: set.New("c1"),
		},
		"single cluster file rename from": {
			prepareFnc: func(basePath string) error {
				return os.WriteFile(filepath.Join(basePath, "c1.kubeconfig"), []byte("123"), 0666)
			},
			clusters: map[string]string{
				"c1": "c1.kubeconfig",
			},
			opFnc: func(basePath string) error {
				return os.Rename(filepath.Join(basePath, "c1.kubeconfig"), filepath.Join(basePath, "c1.kubeconfig.new"))
			},
			wantEventsForClusters: set.New("c1"),
		},
		"single create link": {
			prepareFnc: func(basePath string) error {
				return os.WriteFile(filepath.Join(basePath, "c1.kubeconfig.src"), []byte("123"), 0666)
			},
			clusters: map[string]string{
				"c1": "c1.kubeconfig",
			},
			opFnc: func(basePath string) error {
				return os.Symlink(filepath.Join(basePath, "c1.kubeconfig.src"), filepath.Join(basePath, "c1.kubeconfig"))
			},
			wantEventsForClusters: set.New("c1"),
		},
		"single remove link": {
			// For some reason, on darwin platform, we don't take the symlink removal event.
			// It's not critical to test it on MacOS, so we can skip it for now until it's
			// fixed https://github.com/fsnotify/fsnotify/issues/636.
			skipOnDarwin: true,
			prepareFnc: func(basePath string) error {
				if err := os.WriteFile(filepath.Join(basePath, "c1.kubeconfig.src"), []byte("123"), 0666); err != nil {
					return err
				}
				return os.Symlink(filepath.Join(basePath, "c1.kubeconfig.src"), filepath.Join(basePath, "c1.kubeconfig"))
			},
			clusters: map[string]string{
				"c1": "c1.kubeconfig",
			},
			opFnc: func(basePath string) error {
				return os.Remove(filepath.Join(basePath, "c1.kubeconfig"))
			},
			wantEventsForClusters: set.New("c1"),
		},
		"kubelet atomic volume rotation via ..data": {
			// On Darwin/kqueue, os.Rename("..data_tmp", "..data") emits RENAME on
			// "..data_tmp" rather than CREATE on "..data" (Linux/inotify).
			// TestClustersForPath covers the "..data" lookup cross-platform.
			skipOnDarwin: true,
			prepareFnc: func(basePath string) error {
				ts1 := filepath.Join(basePath, "..2026_12_30_00_00_01")
				if err := os.Mkdir(ts1, 0755); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(ts1, "c1.kubeconfig"), []byte("v1"), 0666); err != nil {
					return err
				}
				if err := os.Symlink("..2026_12_30_00_00_01", filepath.Join(basePath, "..data")); err != nil {
					return err
				}
				return os.Symlink(filepath.Join("..data", "c1.kubeconfig"), filepath.Join(basePath, "c1.kubeconfig"))
			},
			clusters: map[string]string{
				"c1": "c1.kubeconfig",
			},
			opFnc: func(basePath string) error {
				ts2 := filepath.Join(basePath, "..2026_12_30_00_00_02")
				if err := os.Mkdir(ts2, 0755); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(ts2, "c1.kubeconfig"), []byte("v2"), 0666); err != nil {
					return err
				}
				tmpLink := filepath.Join(basePath, "..data_tmp")
				if err := os.Symlink("..2026_12_30_00_00_02", tmpLink); err != nil {
					return err
				}
				return os.Rename(tmpLink, filepath.Join(basePath, "..data"))
			},
			wantEventsForClusters: set.New("c1"),
		},
	}

	for name, tc := range cases {
		if tc.skipOnDarwin && runtime.GOOS == "darwin" {
			continue
		}

		t.Run(name, func(t *testing.T) {
			basePath := t.TempDir()
			if tc.prepareFnc != nil {
				if err := tc.prepareFnc(basePath); err != nil {
					t.Fatalf("unexpected prepare error: %s", err)
				}
			}
			// Using an empty context here to avoid a race condition with the test context when setting the logger.
			ctx := ctrl.LoggerInto(t.Context(), utiltesting.NewLogger(t))
			ctx, cancel := context.WithTimeout(ctx, time.Second)
			wg := sync.WaitGroup{}
			defer func() {
				cancel()
				wg.Wait()
			}()
			watcher := newKubeConfigFSWatcher()

			// start the recorder and the watcher
			gotEventsForClusters := set.New[string]()
			wg.Go(func() {
				for {
					select {
					case ev := <-watcher.reconcile:
						gotEventsForClusters.Insert(ev.Object.GetName())
						if len(gotEventsForClusters) == len(tc.wantEventsForClusters) {
							cancel()
						}
					case <-ctx.Done():
						return
					}
				}
			})
			wg.Go(func() {
				_ = watcher.Start(ctx)
			})
			<-watcher.ready

			gotAddErrors := map[string]error{}
			for c, p := range tc.clusters {
				if err := watcher.AddOrUpdate(c, filepath.Join(basePath, p)); err != nil {
					gotAddErrors[c] = err
				}
			}

			if tc.opFnc != nil {
				if err := tc.opFnc(basePath); err != nil {
					t.Fatalf("unexpected op error: %s", err)
				}
			}
			// wait
			wg.Wait()

			if len(gotAddErrors) > 0 {
				t.Errorf("unexpected add errors:%s", gotAddErrors)
			}

			if diff := cmp.Diff(tc.wantEventsForClusters, gotEventsForClusters); diff != "" {
				t.Errorf("unexpected events for clusters(-want/+got):\n%s", diff)
			}
		})
	}
}

func TestFSWatchAddRm(t *testing.T) {
	basePath := t.TempDir()
	f1Path := filepath.Join(basePath, "file.one")
	f2Path := filepath.Join(basePath, "file.two")
	f3Dir := filepath.Join(basePath, "d1")
	f3Path := filepath.Join(f3Dir, "file.three")
	f4Dir := filepath.Join(basePath, "d2")
	f4Path := filepath.Join(f4Dir, "file.four")
	missingPath := filepath.Join(basePath, "missing", "file.five")
	if err := os.Mkdir(f3Dir, os.ModePerm); err != nil {
		t.Fatalf("failed to create %s: %v", f3Dir, err)
	}

	testCases := map[string]struct {
		notStarted bool
		// clusters maps the cluster names to the kubeconfig paths added before opFnc.
		clusters           map[string]string
		opFnc              func(*KubeConfigFSWatcher) error
		wantOpErr          error
		wantClustersToFile map[string]string
		wantFileToClusters map[string]set.Set[string]
		wantParentDirs     map[string]set.Set[string]
		wantWatchList      []string
	}{
		"add cluster before start": {
			notStarted: true,
			opFnc: func(kcf *KubeConfigFSWatcher) error {
				return kcf.AddOrUpdate("c1", f1Path)
			},
			wantOpErr: errNotStarted,
		},
		"start": {
			wantClustersToFile: map[string]string{},
			wantFileToClusters: map[string]set.Set[string]{},
			wantParentDirs:     map[string]set.Set[string]{},
			wantWatchList:      []string{},
		},
		"add first cluster": {
			opFnc: func(kcf *KubeConfigFSWatcher) error {
				return kcf.AddOrUpdate("c1", f1Path)
			},
			wantClustersToFile: map[string]string{
				"c1": f1Path,
			},
			wantFileToClusters: map[string]set.Set[string]{
				f1Path: set.New("c1"),
			},
			wantParentDirs: map[string]set.Set[string]{
				basePath: set.New(f1Path),
			},
			wantWatchList: []string{
				basePath,
			},
		},
		"add second cluster same path": {
			clusters: map[string]string{
				"c1": f1Path,
			},
			opFnc: func(kcf *KubeConfigFSWatcher) error {
				return kcf.AddOrUpdate("c2", f1Path)
			},
			wantClustersToFile: map[string]string{
				"c1": f1Path,
				"c2": f1Path,
			},
			wantFileToClusters: map[string]set.Set[string]{
				f1Path: set.New("c1", "c2"),
			},
			wantParentDirs: map[string]set.Set[string]{
				basePath: set.New(f1Path),
			},
			wantWatchList: []string{
				basePath,
			},
		},
		"add first cluster again": {
			clusters: map[string]string{
				"c1": f1Path,
				"c2": f1Path,
			},
			opFnc: func(kcf *KubeConfigFSWatcher) error {
				return kcf.AddOrUpdate("c1", f1Path)
			},
			wantClustersToFile: map[string]string{
				"c1": f1Path,
				"c2": f1Path,
			},
			wantFileToClusters: map[string]set.Set[string]{
				f1Path: set.New("c1", "c2"),
			},
			wantParentDirs: map[string]set.Set[string]{
				basePath: set.New(f1Path),
			},
			wantWatchList: []string{
				basePath,
			},
		},
		"add third cluster, different file": {
			clusters: map[string]string{
				"c1": f1Path,
				"c2": f1Path,
			},
			opFnc: func(kcf *KubeConfigFSWatcher) error {
				return kcf.AddOrUpdate("c3", f2Path)
			},
			wantClustersToFile: map[string]string{
				"c1": f1Path,
				"c2": f1Path,
				"c3": f2Path,
			},
			wantFileToClusters: map[string]set.Set[string]{
				f1Path: set.New("c1", "c2"),
				f2Path: set.New("c3"),
			},
			wantParentDirs: map[string]set.Set[string]{
				basePath: set.New(f1Path, f2Path),
			},
			wantWatchList: []string{
				basePath,
			},
		},
		"add fourth cluster, missing dir": {
			clusters: map[string]string{
				"c1": f1Path,
				"c2": f1Path,
				"c3": f2Path,
			},
			opFnc: func(kcf *KubeConfigFSWatcher) error {
				return kcf.AddOrUpdate("c4", missingPath)
			},
			wantOpErr: os.ErrNotExist,
			wantClustersToFile: map[string]string{
				"c1": f1Path,
				"c2": f1Path,
				"c3": f2Path,
			},
			wantFileToClusters: map[string]set.Set[string]{
				f1Path: set.New("c1", "c2"),
				f2Path: set.New("c3"),
			},
			wantParentDirs: map[string]set.Set[string]{
				basePath: set.New(f1Path, f2Path),
			},
			wantWatchList: []string{
				basePath,
			},
		},
		"create dir and add fourth cluster": {
			clusters: map[string]string{
				"c1": f1Path,
				"c2": f1Path,
				"c3": f2Path,
			},
			opFnc: func(kcf *KubeConfigFSWatcher) error {
				err := os.Mkdir(f4Dir, os.ModePerm)
				if err != nil {
					return err
				}
				return kcf.AddOrUpdate("c4", f4Path)
			},
			wantClustersToFile: map[string]string{
				"c1": f1Path,
				"c2": f1Path,
				"c3": f2Path,
				"c4": f4Path,
			},
			wantFileToClusters: map[string]set.Set[string]{
				f1Path: set.New("c1", "c2"),
				f2Path: set.New("c3"),
				f4Path: set.New("c4"),
			},
			wantParentDirs: map[string]set.Set[string]{
				basePath: set.New(f1Path, f2Path),
				f4Dir:    set.New(f4Path),
			},
			wantWatchList: []string{
				basePath,
				f4Dir,
			},
		},
		"change the file for c3": {
			clusters: map[string]string{
				"c1": f1Path,
				"c2": f1Path,
				"c3": f2Path,
				"c4": f3Path,
			},
			opFnc: func(kcf *KubeConfigFSWatcher) error {
				return kcf.AddOrUpdate("c3", f3Path)
			},
			wantClustersToFile: map[string]string{
				"c1": f1Path,
				"c2": f1Path,
				"c3": f3Path,
				"c4": f3Path,
			},
			wantFileToClusters: map[string]set.Set[string]{
				f1Path: set.New("c1", "c2"),
				f3Path: set.New("c4", "c3"),
			},
			wantParentDirs: map[string]set.Set[string]{
				basePath: set.New(f1Path),
				f3Dir:    set.New(f3Path),
			},
			wantWatchList: []string{
				basePath,
				f3Dir,
			},
		},
		"remove three clusters": {
			clusters: map[string]string{
				"c1": f1Path,
				"c2": f1Path,
				"c3": f3Path,
				"c4": f3Path,
			},
			opFnc: func(kcf *KubeConfigFSWatcher) error {
				return errors.Join(
					kcf.Remove("c1"),
					kcf.Remove("c3"),
					kcf.Remove("c4"),
				)
			},
			wantClustersToFile: map[string]string{
				"c2": f1Path,
			},
			wantFileToClusters: map[string]set.Set[string]{
				f1Path: set.New("c2"),
			},
			wantParentDirs: map[string]set.Set[string]{
				basePath: set.New(f1Path),
			},
			wantWatchList: []string{
				basePath,
			},
		},
		"remove an unknown cluster": {
			clusters: map[string]string{
				"c2": f1Path,
			},
			opFnc: func(kcf *KubeConfigFSWatcher) error {
				return kcf.Remove("c1")
			},
			wantClustersToFile: map[string]string{
				"c2": f1Path,
			},
			wantFileToClusters: map[string]set.Set[string]{
				f1Path: set.New("c2"),
			},
			wantParentDirs: map[string]set.Set[string]{
				basePath: set.New(f1Path),
			},
			wantWatchList: []string{
				basePath,
			},
		},
		"remove the last cluster": {
			clusters: map[string]string{
				"c2": f1Path,
			},
			opFnc: func(kcf *KubeConfigFSWatcher) error {
				return kcf.Remove("c2")
			},
			wantClustersToFile: map[string]string{},
			wantFileToClusters: map[string]set.Set[string]{},
			wantParentDirs:     map[string]set.Set[string]{},
			wantWatchList:      []string{},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			// Using an empty context here to avoid a race condition with the test context when setting the logger.
			ctx := ctrl.LoggerInto(t.Context(), utiltesting.NewLogger(t))
			ctx, cancel := context.WithCancel(ctx)
			wg := sync.WaitGroup{}
			defer func() {
				cancel()
				wg.Wait()
			}()

			w := newKubeConfigFSWatcher()
			if !tc.notStarted {
				wg.Go(func() {
					_ = w.Start(ctx)
				})
				<-w.ready
			}

			for cluster, path := range tc.clusters {
				if err := w.AddOrUpdate(cluster, path); err != nil {
					t.Fatalf("failed to add cluster %q: %v", cluster, err)
				}
			}

			var gotErr error
			if tc.opFnc != nil {
				gotErr = tc.opFnc(w)
			}
			if diff := cmp.Diff(tc.wantOpErr, gotErr, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("unexpected error(-want/+got):\n%s", diff)
			}

			if tc.wantClustersToFile != nil {
				if diff := cmp.Diff(tc.wantClustersToFile, w.clusterToFile, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("unexpected clusterToFile(-want/+got):\n%s", diff)
				}
			}

			if tc.wantFileToClusters != nil {
				if diff := cmp.Diff(tc.wantFileToClusters, w.fileToClusters, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("unexpected fileToClusters(-want/+got):\n%s", diff)
				}
			}

			if tc.wantParentDirs != nil {
				if diff := cmp.Diff(tc.wantParentDirs, w.parentDirToFiles, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("unexpected parent dir(-want/+got):\n%s", diff)
				}
			}

			if tc.wantWatchList != nil {
				if diff := cmp.Diff(tc.wantWatchList, w.watcher.WatchList(), cmpopts.EquateEmpty(), cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
					t.Errorf("unexpected watch list(-want/+got):\n%s", diff)
				}
			}
		})
	}
}

func TestClustersForPath(t *testing.T) {
	w := newKubeConfigFSWatcher()
	w.clusterToFile = map[string]string{
		"c1": "/etc/multikueue/kubeconfigs/c1.kubeconfig",
		"c2": "/etc/multikueue/kubeconfigs/c1.kubeconfig",
		"c3": "/etc/multikueue/kubeconfigs/c3.kubeconfig",
		"c4": "/etc/multikueue/other/c4.kubeconfig",
	}
	w.fileToClusters = map[string]set.Set[string]{
		"/etc/multikueue/kubeconfigs/c1.kubeconfig": set.New("c1", "c2"),
		"/etc/multikueue/kubeconfigs/c3.kubeconfig": set.New("c3"),
		"/etc/multikueue/other/c4.kubeconfig":       set.New("c4"),
	}
	w.parentDirToFiles = map[string]set.Set[string]{
		"/etc/multikueue/kubeconfigs": set.New(
			"/etc/multikueue/kubeconfigs/c1.kubeconfig",
			"/etc/multikueue/kubeconfigs/c3.kubeconfig",
		),
		"/etc/multikueue/other": set.New(
			"/etc/multikueue/other/c4.kubeconfig",
		),
	}

	cases := map[string]struct {
		eventPath    string
		wantClusters set.Set[string]
	}{
		"exact file match": {
			eventPath:    "/etc/multikueue/kubeconfigs/c1.kubeconfig",
			wantClusters: set.New("c1", "c2"),
		},
		"atomic rotation via ..data notifies all clusters in dir": {
			eventPath:    "/etc/multikueue/kubeconfigs/..data",
			wantClusters: set.New("c1", "c2", "c3"),
		},
		"atomic rotation in another dir only notifies that dir": {
			eventPath:    "/etc/multikueue/other/..data",
			wantClusters: set.New("c4"),
		},
		"unrelated file returns empty": {
			eventPath:    "/etc/multikueue/kubeconfigs/other.kubeconfig",
			wantClusters: set.New[string](),
		},
		"..data in unwatched dir returns empty": {
			eventPath:    "/etc/multikueue/unwatched/..data",
			wantClusters: set.New[string](),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := set.New(w.clustersForPath(tc.eventPath)...)
			if diff := cmp.Diff(tc.wantClusters, got); diff != "" {
				t.Errorf("unexpected clusters (-want/+got):\n%s", diff)
			}
		})
	}
}
