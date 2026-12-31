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

import { TableCell } from "@mui/material";
import { type Workload, WorkloadConditionType } from "../types";

const formatter = new Intl.DateTimeFormat(undefined, { dateStyle: "medium", timeStyle: "medium" });

const timestamp = (value?: string | number | null) => {
  if (value == null) return "—";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "—";
  return (
    <time dateTime={date.toISOString()} title={date.toISOString()}>
      {formatter.format(date)}
    </time>
  );
};

type WorkloadTimeHeadersProps = { withPods?: boolean; newestFirst?: boolean };

const WorkloadTimeHeaders = ({ withPods, newestFirst = true }: WorkloadTimeHeadersProps) => (
  <>
    <TableCell sortDirection={newestFirst ? "desc" : false}>Created{newestFirst && " ↓"}</TableCell>
    <TableCell title="When Kueue most recently admitted this workload">Admitted at</TableCell>
    {withPods && (
      <TableCell title="Earliest start reported by a pod currently visible for this workload">
        First pod start
      </TableCell>
    )}
  </>
);

type WorkloadTimesProps = {
  workload: Workload & { pods?: { status?: { startTime?: string } }[] };
  withPods?: boolean;
};

const WorkloadTimes = ({ workload, withPods }: WorkloadTimesProps) => {
  const admitted = workload.status?.conditions?.find(
    (c) => c.type === WorkloadConditionType.Admitted && c.status === "True"
  );
  const starts = withPods
    ? (workload.pods ?? [])
        .map((p) => Date.parse(p.status?.startTime ?? ""))
        .filter(Number.isFinite)
    : [];
  return (
    <>
      <TableCell>{timestamp(workload.metadata?.creationTimestamp)}</TableCell>
      <TableCell>{timestamp(admitted?.lastTransitionTime)}</TableCell>
      {withPods && (
        <TableCell>
          {starts.length ? timestamp(starts.reduce((a, b) => Math.min(a, b))) : "—"}
        </TableCell>
      )}
    </>
  );
};

export { WorkloadTimeHeaders, WorkloadTimes };
