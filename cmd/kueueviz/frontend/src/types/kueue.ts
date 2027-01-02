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

export type TopologyLevel = {
  nodeLabel: string;
};

export type TopologySpec = {
  levels?: TopologyLevel[];
};

export type Topology = {
  name: string;
  spec?: TopologySpec;
};

export type TopologyResourceFlavor = {
  name: string;
  nodeLabels?: Record<string, string>;
};

export type TopologyDetail = Topology & {
  flavors?: TopologyResourceFlavor[];
  omittedPanels?: string[];
};

export type AdmissionCheckParametersReference = {
  apiGroup?: string;
  kind?: string;
  name?: string;
};

export type AdmissionCheckSpec = {
  controllerName?: string;
  parameters?: AdmissionCheckParametersReference;
};

export type AdmissionCheckStatus = {
  conditions?: Condition[];
};

export type AdmissionCheck = {
  name: string;
  spec?: AdmissionCheckSpec;
  status?: AdmissionCheckStatus;
};

export type AdmissionCheckClusterQueue = {
  name: string;
  onFlavors?: string[];
};

export type AdmissionCheckDetail = AdmissionCheck & {
  clusterQueues?: AdmissionCheckClusterQueue[];
  omittedPanels?: string[];
};

export type TopologyAssignmentSliceLevelIndividualValues = {
  prefix?: string;
  suffix?: string;
  roots?: string[];
};

export type TopologyAssignmentSliceLevelValues = {
  universal?: string;
  individual?: TopologyAssignmentSliceLevelIndividualValues;
};

export type TopologyAssignmentSlicePodCounts = {
  universal?: number;
  individual?: number[];
};

export type TopologyAssignmentSlice = {
  domainCount?: number;
  valuesPerLevel?: TopologyAssignmentSliceLevelValues[];
  podCounts?: TopologyAssignmentSlicePodCounts;
};

export type TopologyAssignment = {
  levels?: string[];
  slices?: TopologyAssignmentSlice[];
};
