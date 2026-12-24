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

package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

func TestParse(t *testing.T) {
	cases := map[string]struct {
		cfg       Configuration
		want      *ParsedConfiguration
		wantError error
	}{
		"default configuration": {
			cfg:  Default(),
			want: &ParsedConfiguration{NegativeBoostValue: 100000, Ordering: DefaultOrder},
		},
		"positive negativeBoost": {
			cfg: Configuration{
				TimeSharing: TimeSharing{Interval: "30m", NegativeBoost: 500},
			},
			want: &ParsedConfiguration{TimeSharingInterval: 30 * time.Minute, NegativeBoostValue: 500, Ordering: DefaultOrder},
		},
		"zero negativeBoost": {
			cfg: Configuration{
				TimeSharing: TimeSharing{Interval: "30m", NegativeBoost: 0},
			},
			want: &ParsedConfiguration{TimeSharingInterval: 30 * time.Minute, Ordering: DefaultOrder},
		},
		"negative negativeBoost": {
			cfg: Configuration{
				TimeSharing: TimeSharing{Interval: "30m", NegativeBoost: -100000},
			},
			wantError: ErrInvalidNegativeBoost,
		},
		"RoundRobin ordering": {
			cfg: Configuration{
				TimeSharing: TimeSharing{Interval: "30m", NegativeBoost: 500, Ordering: new(RoundRobin)},
			},
			want: &ParsedConfiguration{TimeSharingInterval: 30 * time.Minute, NegativeBoostValue: 500, Ordering: RoundRobin},
		},
		"invalid ordering": {
			cfg: Configuration{
				TimeSharing: TimeSharing{Interval: "30m", NegativeBoost: 500, Ordering: new(TimeSharingOrdering("Fifo"))},
			},
			wantError: ErrInvalidOrdering,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := Parse(tc.cfg)
			if diff := cmp.Diff(tc.wantError, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Parse() error (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Parse() (-want +got):\n%s", diff)
			}
		})
	}
}

func TestLoadOrdering(t *testing.T) {
	cases := map[string]struct {
		yaml    string
		want    *ParsedConfiguration
		wantErr error
	}{
		"omitted ordering defaults to DefaultOrder": {
			yaml: "timeSharing:\n  interval: 30m\n",
			want: &ParsedConfiguration{TimeSharingInterval: 30 * time.Minute, NegativeBoostValue: 100000, Ordering: DefaultOrder},
		},
		"null ordering defaults to DefaultOrder": {
			yaml: "timeSharing:\n  ordering: null\n",
			want: &ParsedConfiguration{NegativeBoostValue: 100000, Ordering: DefaultOrder},
		},
		"explicit DefaultOrder": {
			yaml: "timeSharing:\n  ordering: DefaultOrder\n",
			want: &ParsedConfiguration{NegativeBoostValue: 100000, Ordering: DefaultOrder},
		},
		"explicit RoundRobin": {
			yaml: "timeSharing:\n  ordering: RoundRobin\n",
			want: &ParsedConfiguration{NegativeBoostValue: 100000, Ordering: RoundRobin},
		},
		"empty string": {
			yaml:    "timeSharing:\n  ordering: \"\"\n",
			wantErr: ErrInvalidOrdering,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}

			got, err := Load(path)
			if diff := cmp.Diff(tc.wantErr, err, cmpopts.EquateErrors()); diff != "" {
				t.Errorf("Load() error (-want,+got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Load() (-want,+got):\n%s", diff)
			}
		})
	}
}
