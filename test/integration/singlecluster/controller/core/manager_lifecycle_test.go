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

package core

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"sigs.k8s.io/kueue/test/integration/framework"
	"sigs.k8s.io/kueue/test/util/behavioral"
)

// gatedSyncCache holds back the cache sync result until release is closed,
// simulating a manager whose initial cache synchronization takes a while.
type gatedSyncCache struct {
	cache.Cache
	syncStarted chan struct{}
	release     chan struct{}
	startOnce   sync.Once
	synced      *atomic.Bool
}

func (c *gatedSyncCache) WaitForCacheSync(ctx context.Context) bool {
	c.startOnce.Do(func() { close(c.syncStarted) })
	select {
	case <-c.release:
	case <-ctx.Done():
		return false
	}
	synced := c.Cache.WaitForCacheSync(ctx)
	if synced {
		c.synced.Store(true)
	}
	return synced
}

var _ = ginkgo.Describe("Manager lifecycle", func() {
	ginkgo.It("StartManager waits for the manager cache to sync before returning", func() {
		syncStarted := make(chan struct{})
		releaseSync := make(chan struct{})
		var releaseOnce sync.Once
		release := func() {
			releaseOnce.Do(func() { close(releaseSync) })
		}
		var synced atomic.Bool

		newCache := func(cfg *rest.Config, opts cache.Options) (cache.Cache, error) {
			baseCache, err := cache.New(cfg, opts)
			if err != nil {
				return nil, err
			}
			return &gatedSyncCache{
				Cache:       baseCache,
				syncStarted: syncStarted,
				release:     releaseSync,
				synced:      &synced,
			}, nil
		}

		// DeferCleanup runs in LIFO order, so on a failed assertion the cache
		// gate is released before StopManager cancels the manager.
		ginkgo.DeferCleanup(fwk.StopManager, ctx)
		ginkgo.DeferCleanup(release)

		startDone := make(chan struct{})
		go func() {
			defer close(startDone)
			defer ginkgo.GinkgoRecover()
			fwk.StartManager(ctx, cfg, func(_ context.Context, mgr manager.Manager) {
				// Start the webhook server, which StartManager waits on before returning.
				_ = mgr.GetWebhookServer()
			}, framework.WithNewCache(newCache))
		}()

		gomega.Eventually(syncStarted).WithTimeout(behavioral.Timeout).Should(gomega.BeClosed())

		// With cache sync held, StartManager must stay blocked. If it returned
		// here, stopping the manager could trip controller-runtime#3629.
		gomega.Consistently(startDone).WithTimeout(behavioral.ShortTimeout).ShouldNot(gomega.BeClosed(), "StartManager returned before the manager cache synced")

		release()
		gomega.Eventually(startDone).WithTimeout(behavioral.Timeout).Should(gomega.BeClosed())
		gomega.Expect(synced.Load()).To(gomega.BeTrue(), "StartManager returned before the manager cache synced")

		ginkgo.By("stopping the manager right after it finished starting")
		fwk.StopManager(ctx)
	})
})
