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

import type { KubernetesEvent } from "../types";

export const formatEventTimestamp = (timestamp?: string | null) => {
  if (!timestamp) return "N/A";

  const date = new Date(timestamp);
  if (Number.isNaN(date.getTime())) return "N/A";

  return `${date.toISOString().replace("T", "@").slice(0, 19)} UTC`;
};

export const getEventTimestamp = (event?: KubernetesEvent) =>
  event?.firstTimestamp ||
  event?.eventTime ||
  event?.lastTimestamp ||
  event?.series?.lastObservedTime ||
  "";

export const compareEvents = (a: KubernetesEvent, b: KubernetesEvent, oldestFirst = false) => {
  const aTime = new Date(getEventTimestamp(a)).getTime();
  const bTime = new Date(getEventTimestamp(b)).getTime();
  const aHasValidTime = !Number.isNaN(aTime);
  const bHasValidTime = !Number.isNaN(bTime);

  if (aHasValidTime !== bHasValidTime) return aHasValidTime ? -1 : 1;
  if (aHasValidTime && aTime !== bTime) return oldestFirst ? aTime - bTime : bTime - aTime;

  return (
    (a.reason || "").localeCompare(b.reason || "") ||
    (a.metadata?.name || "").localeCompare(b.metadata?.name || "")
  );
};
