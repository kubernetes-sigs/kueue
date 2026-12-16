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

package api

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"
)

func TestTruncateConditionMessage(t *testing.T) {
	cases := map[string]struct {
		message string
		want    string
	}{
		"short message is unchanged": {
			message: "Quota reserved",
			want:    "Quota reserved",
		},
		"ASCII message at the limit is unchanged": {
			message: strings.Repeat("a", maxConditionMsgSize),
			want:    strings.Repeat("a", maxConditionMsgSize),
		},
		"ASCII message over the limit is cut at the byte limit": {
			message: strings.Repeat("a", maxConditionMsgSize+1),
			want:    strings.Repeat("a", maxConditionMsgSize-len(" ...")) + " ...",
		},
		"multi-byte message over the limit is cut on a rune boundary": {
			// 10923 * 3 = 32769 bytes. A cut at byte 32764 would fall inside
			// the 10922nd rune, so the cut moves back to its first byte.
			message: strings.Repeat("€", 10923),
			want:    strings.Repeat("€", 10921) + " ...",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := TruncateConditionMessage(tc.message)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Unexpected message (-want,+got):\n%s", diff)
			}
			if !utf8.ValidString(got) {
				t.Errorf("Truncated message is not valid UTF-8")
			}
			if len(got) > maxConditionMsgSize {
				t.Errorf("Truncated message has %d bytes, want at most %d", len(got), maxConditionMsgSize)
			}
		})
	}
}

func TestTruncateEventMessage(t *testing.T) {
	cases := map[string]struct {
		message string
		want    string
	}{
		"ASCII message over the limit is cut at the byte limit": {
			message: strings.Repeat("a", maxEventMsgSize+1),
			want:    strings.Repeat("a", maxEventMsgSize-len(" ...")) + " ...",
		},
		"multi-byte message over the limit is cut on a rune boundary": {
			// 1 + 342 * 3 = 1027 bytes. A cut at byte 1020 would fall inside
			// the 340th rune, so the cut moves back to its first byte.
			message: "a" + strings.Repeat("€", 342),
			want:    "a" + strings.Repeat("€", 339) + " ...",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := TruncateEventMessage(tc.message)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Unexpected message (-want,+got):\n%s", diff)
			}
			if !utf8.ValidString(got) {
				t.Errorf("Truncated message is not valid UTF-8")
			}
		})
	}
}
