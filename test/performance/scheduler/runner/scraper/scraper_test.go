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

package scraper

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

func TestRun(t *testing.T) {
	cases := map[string]struct {
		// cancelDuringFirstScrape makes the scraper tick every millisecond and
		// the endpoint end the run on the first request, holding that request
		// until it is canceled. Otherwise the run ends before Run starts.
		cancelDuringFirstScrape bool
		// body is the response to each request that does not end the run.
		body        string
		wantSamples []string
	}{
		"stores a sample when the run ends before the first tick": {
			body:        "kueue_admission_attempts_total 3\n",
			wantSamples: []string{"kueue_admission_attempts_total 3\n"},
		},
		"stores a sample when the run ends during a scrape": {
			cancelDuringFirstScrape: true,
			body:                    "kueue_admission_attempts_total 3\n",
			wantSamples:             []string{"kueue_admission_attempts_total 3\n"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 && tc.cancelDuringFirstScrape {
					cancel()
					<-r.Context().Done()
					return
				}
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			interval := time.Hour
			if tc.cancelDuringFirstScrape {
				interval = time.Millisecond
			} else {
				cancel()
			}
			output := filepath.Join(t.TempDir(), "metricsDump.tgz")

			if err := NewScraper(interval, server.URL, "%d.prometheus").Run(ctx, output); err != nil {
				t.Fatalf("Run() error = %v", err)
			}

			f, err := os.Open(output)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			gz, err := gzip.NewReader(f)
			if err != nil {
				t.Fatal(err)
			}
			tr := tar.NewReader(gz)
			var gotSamples []string
			for {
				_, err := tr.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				sample, err := io.ReadAll(tr)
				if err != nil {
					t.Fatal(err)
				}
				gotSamples = append(gotSamples, string(sample))
			}
			if diff := cmp.Diff(tc.wantSamples, gotSamples); diff != "" {
				t.Errorf("Unexpected samples in the archive (-want,+got):\n%s", diff)
			}
		})
	}
}

// hangingTransport never answers; it returns when the request's context ends.
type hangingTransport struct{}

func (hangingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestRunFinalScrapeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		s := NewScraper(time.Hour, "http://metrics.invalid/metrics", "%d.prometheus")
		s.c.Transport = hangingTransport{}
		start := time.Now()

		err := s.Run(ctx, filepath.Join(t.TempDir(), "metricsDump.tgz"))
		if diff := cmp.Diff(context.DeadlineExceeded, err, cmpopts.EquateErrors()); diff != "" {
			t.Errorf("Run() error (-want,+got):\n%s", diff)
		}
		if diff := cmp.Diff(finalScrapeTimeout, time.Since(start)); diff != "" {
			t.Errorf("Unexpected final scrape duration (-want,+got):\n%s", diff)
		}
	})
}
