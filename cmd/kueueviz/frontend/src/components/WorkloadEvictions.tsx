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

import {
  Box,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
  Typography,
} from "@mui/material";
import type { KubernetesEvent, Workload } from "../types";
import { compareEvents, formatEventTimestamp } from "../utils/events";

const podsReadyTimeoutCauses = new Map([
  ["WaitForStart", "Not all pods became ready before the startup timeout."],
  ["WaitForRecovery", "Pods did not recover readiness before the recovery timeout."],
  ["WaitForScheduling", "Not all required pods were scheduled before the scheduling timeout."],
]);

const eventCount = (event: KubernetesEvent) => event.series?.count || event.count || 1;

type EvictionTimelineProps = {
  events: KubernetesEvent[];
  loading: boolean;
  error?: string | null;
};

const EvictionTimeline = ({ events, loading, error }: EvictionTimelineProps) => (
  <Box component="details" sx={{ mt: 1 }}>
    <Box component="summary" sx={{ cursor: "pointer" }}>
      Eviction timeline
    </Box>
    {error ? (
      <Typography color="error">Could not load eviction events: {error}</Typography>
    ) : loading ? (
      <Typography color="text.secondary">Loading eviction events…</Typography>
    ) : !events.length ? (
      <Typography color="text.secondary">
        Individual eviction timestamps are unavailable. No matching Kubernetes Events are retained.
      </Typography>
    ) : (
      <>
        <Typography variant="body2" color="text.secondary" sx={{ my: 1 }}>
          Retained Kubernetes Events, oldest first. Older events may have expired. Repeated events
          show only their first and last observations.
        </Typography>
        <TableContainer>
          <Table size="small" aria-label="Eviction timeline">
            <TableHead>
              <TableRow>
                <TableCell>First observed</TableCell>
                <TableCell>Last observed</TableCell>
                <TableCell>Occurrences</TableCell>
                <TableCell>Reason</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {events.map((event) => {
                const count = eventCount(event);
                const last = event.series?.lastObservedTime || event.lastTimestamp;
                const first =
                  event.firstTimestamp || event.eventTime || (count === 1 ? last : undefined);
                return (
                  <TableRow key={event.metadata.uid}>
                    <TableCell>{formatEventTimestamp(first)}</TableCell>
                    <TableCell>{count > 1 ? formatEventTimestamp(last) : "—"}</TableCell>
                    <TableCell>{count}</TableCell>
                    <TableCell>{event.reason}</TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        </TableContainer>
      </>
    )}
  </Box>
);

type WorkloadEvictionsProps = {
  workload: Workload;
  events: KubernetesEvent[] | null;
  eventError?: string | null;
};

const WorkloadEvictions = ({ workload, events, eventError }: WorkloadEvictionsProps) => {
  const evictions = workload.status?.schedulingStats?.evictions ?? [];
  // The events endpoint can return events for a previous Workload with the same name.
  const uid = workload.metadata?.uid;
  const timeline = (events ?? [])
    .filter(
      (event) =>
        uid &&
        event.involvedObject?.uid === uid &&
        (event.reason === "Evicted" || event.reason?.startsWith("EvictedDueTo"))
    )
    .sort((a, b) => compareEvents(a, b, true));
  const recorded = evictions.filter(({ count }) => count > 0).sort((a, b) => b.count - a.count);
  if (!recorded.length && !timeline.length) return null;

  const total = recorded.reduce((sum, { count }) => sum + count, 0);
  return (
    <Box component="section" aria-label="Recorded evictions" sx={{ mb: 2 }}>
      <Typography variant="h6">
        {total ? `${total} recorded ${total === 1 ? "eviction" : "evictions"}` : "Evictions"}
      </Typography>
      {total > 0 && (
        <Box component="ul" sx={{ mt: 0.5, mb: 0.5, p: 0, listStyle: "none" }}>
          {recorded.map(({ count, reason, underlyingCause }) => {
            const explanation =
              reason === "PodsReadyTimeout" && podsReadyTimeoutCauses.get(underlyingCause);
            return (
              <li key={JSON.stringify([reason, underlyingCause])}>
                {count} × {reason}
                {underlyingCause && ` / ${underlyingCause}`}
                {explanation && ` — ${explanation}`}
              </li>
            );
          })}
        </Box>
      )}
      <EvictionTimeline events={timeline} loading={events === null} error={eventError} />
    </Box>
  );
};

export default WorkloadEvictions;
