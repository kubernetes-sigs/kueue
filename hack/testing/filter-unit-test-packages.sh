#!/usr/bin/env bash

# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -o errexit
set -o nounset
set -o pipefail

# These packages test the performance tooling without running a benchmark or cluster: all of
# multikueue, and only the scheduler generator, controller, recorder and scraper (matched exactly, so scheduler/runner and checker stay out).
# test/util/behavioral is also matched exactly, so its e2e subpackage stays out.
# test/manifests checks the manifests under config/ without a cluster.
awk 'index($0, "/test/") == 0 || /^sigs[.]k8s[.]io\/kueue\/test\/performance\/multikueue(\/|$)/ || /^sigs[.]k8s[.]io\/kueue\/test\/performance\/scheduler\/runner\/generator$/ || /^sigs[.]k8s[.]io\/kueue\/test\/performance\/scheduler\/runner\/controller$/ || /^sigs[.]k8s[.]io\/kueue\/test\/performance\/scheduler\/runner\/recorder$/ || /^sigs[.]k8s[.]io\/kueue\/test\/performance\/scheduler\/runner\/scraper$/ || /^sigs[.]k8s[.]io\/kueue\/test\/util\/behavioral$/ || /^sigs[.]k8s[.]io\/kueue\/test\/manifests$/'
