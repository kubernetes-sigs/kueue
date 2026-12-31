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

export enum TaintEffect {
  NoSchedule = "NoSchedule",
  PreferNoSchedule = "PreferNoSchedule",
  NoExecute = "NoExecute",
}

export type Taint = {
  key: string;
  value?: string;
  effect: TaintEffect;
};

export enum TolerationOperator {
  Exists = "Exists",
  Equal = "Equal",
  LessThan = "Lt",
  GreaterThan = "Gt",
}

export type Toleration = {
  key?: string;
  operator?: TolerationOperator;
  value?: string;
  effect?: TaintEffect;
  tolerationSeconds?: number;
};

export type ObjectMeta = {
  name?: string;
  uid?: string;
};

export type KubernetesEvent = {
  metadata: ObjectMeta;
  involvedObject?: { uid?: string };
  reason?: string;
  count?: number;
  firstTimestamp?: string | null;
  lastTimestamp?: string | null;
  eventTime?: string | null;
  series?: { count: number; lastObservedTime: string };
};

export type ConditionStatus = "True" | "False" | "Unknown";

export type Condition = {
  type: string;
  status: ConditionStatus;
  reason: string;
  message: string;
};
