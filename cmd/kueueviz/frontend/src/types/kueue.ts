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

import type { Condition } from "./kubernetes";

export enum WorkloadConditionType {
  Admitted = "Admitted",
  QuotaReserved = "QuotaReserved",
  Finished = "Finished",
  Preempted = "Preempted",
  Evicted = "Evicted",
}

export type PodSet = {
  count?: number;
};

export type WorkloadSpec = {
  podSets?: PodSet[];
};

export type WorkloadStatus = {
  conditions?: Condition[];
};

export type Workload = {
  spec?: WorkloadSpec;
  status?: WorkloadStatus;
};

export type ResourceUsage = {
  name: string;
  total?: number;
  borrowed?: number;
};

export type FlavorUsage = {
  name: string;
  resources: ResourceUsage[];
};

export type RawResourceUsage = {
  name: string;
  total?: string;
};

/**
 * FlavorUsage with unconverted resource.Quantity strings such as "500m" or "8Gi",
 * as sent by the LocalQueue detail endpoint.
 */
export type RawFlavorUsage = {
  name: string;
  resources: RawResourceUsage[];
};

export type ResourceQuota = {
  name: string;
  nominalQuota: number;
  borrowingLimit?: number;
  lendingLimit?: number;
};

export type FlavorQuota = {
  name: string;
  resources: ResourceQuota[];
};

export type ResourceGroup = {
  coveredResources: string[];
  flavors: FlavorQuota[];
};

export type ClusterQueueSpec = {
  cohortName?: string;
  resourceGroups?: ResourceGroup[];
};

export type ClusterQueueStatus = {
  flavorsUsage?: FlavorUsage[];
};

export type ClusterQueue = {
  spec?: ClusterQueueSpec;
  status?: ClusterQueueStatus;
};

/** Flat ClusterQueue, as sent by the list and dashboard endpoints. */
export type ClusterQueueSummary = {
  name: string;
  cohort: string;
  resourceGroups: ResourceGroup[];
  flavorsUsage: FlavorUsage[];
};
