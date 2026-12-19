/*
Copyright 2024 The Kubernetes Authors.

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

import { useState } from "react";
import { useParams, Link } from "react-router-dom";
import {
  Box,
  Typography,
  Paper,
  CircularProgress,
  Grid,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
} from "@mui/material";
import useWebSocket from "../hooks/useWebSocket";
import "../App.css";
import ErrorMessage from "../components/ErrorMessage";
import ViewYamlButton from "../components/ViewYamlButton";
import WorkloadQuota from "../components/WorkloadQuota";
import { WorkloadConditionType } from "../types";
import { getWorkloadStatus, podCount } from "../utils/workloadStatus";

export const formatEventTimestamp = (timestamp) => {
  if (!timestamp) return "N/A";

  const date = new Date(timestamp);
  if (Number.isNaN(date.getTime())) return "N/A";

  return `${date.toISOString().replace("T", "@").slice(0, 19)} UTC`;
};

export const getEventTimestamp = (event) =>
  event?.firstTimestamp || event?.eventTime || event?.lastTimestamp || "";

export const compareEvents = (a, b) => {
  const aTime = new Date(getEventTimestamp(a)).getTime();
  const bTime = new Date(getEventTimestamp(b)).getTime();
  const aHasValidTime = !Number.isNaN(aTime);
  const bHasValidTime = !Number.isNaN(bTime);

  if (aHasValidTime !== bHasValidTime) return aHasValidTime ? -1 : 1;
  if (aHasValidTime && aTime !== bTime) return bTime - aTime;

  return (
    (a.reason || "").localeCompare(b.reason || "") ||
    (a.metadata?.name || "").localeCompare(b.metadata?.name || "")
  );
};

const WorkloadOutcome = ({ workload }) => {
  const status = getWorkloadStatus(workload);
  const conditions = workload.status?.conditions ?? [];
  const find = (type, value) => conditions.find((c) => c.type === type && c.status === value);
  let condition = find(status, "True");
  if (status === "Pending") {
    condition =
      find(WorkloadConditionType.Evicted, "True") ??
      find(WorkloadConditionType.QuotaReserved, "False") ??
      find(WorkloadConditionType.Admitted, "False");
  } else if (status === WorkloadConditionType.QuotaReserved) {
    condition = find(WorkloadConditionType.Admitted, "False") ?? condition;
  }
  const label = condition?.type === WorkloadConditionType.Evicted ? condition.type : status;
  const stale =
    condition?.observedGeneration > 0 &&
    condition.observedGeneration < workload.metadata?.generation;

  return (
    <Box sx={{ mb: 2 }} aria-label="Workload status" component="section">
      <Typography variant="h6">
        {label}
        {condition?.reason && condition.reason !== label && ` · ${condition.reason}`}
      </Typography>
      {condition?.message && <Typography>{condition.message}</Typography>}
      {condition?.lastTransitionTime && (
        <Typography variant="body2" color="text.secondary">
          Last transition: {formatEventTimestamp(condition.lastTransitionTime)}
        </Typography>
      )}
      {stale && (
        <Typography variant="body2" color="text.secondary">
          Reported for generation {condition.observedGeneration}; current generation is{" "}
          {workload.metadata.generation}.
        </Typography>
      )}
    </Box>
  );
};

const podsReadyTimeoutCauses = new Map([
  ["WaitForStart", "Not all pods became ready before the startup timeout."],
  ["WaitForRecovery", "Pods did not recover readiness before the recovery timeout."],
  ["WaitForScheduling", "Not all required pods were scheduled before the scheduling timeout."],
]);

const WorkloadEvictions = ({ evictions = [] }) => {
  const recorded = evictions.filter(({ count }) => count > 0).sort((a, b) => b.count - a.count);
  if (!recorded.length) return null;

  const total = recorded.reduce((sum, { count }) => sum + count, 0);
  return (
    <Box component="section" aria-label="Recorded evictions" sx={{ mb: 2 }}>
      <Typography variant="h6">
        {total} recorded {total === 1 ? "eviction" : "evictions"}
      </Typography>
      <Box component="ul" sx={{ mt: 0.5, mb: 0.5, pl: 3 }}>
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
      <Typography variant="body2" color="text.secondary">
        These counts are grouped by cause. Individual eviction times are not recorded in these
        statistics.
      </Typography>
    </Box>
  );
};

const WorkloadDetail = () => {
  const { namespace, workloadName } = useParams();
  const workloadUrl = `/ws/workload/${namespace}/${workloadName}`;
  const eventsUrl = `/ws/workload/${namespace}/${workloadName}/events`;

  const { data: workload, error: workloadError } = useWebSocket(workloadUrl);
  const { data: eventData, error: eventError } = useWebSocket(eventsUrl);

  const [events, setEvents] = useState(null);
  const [seenEvents, setSeenEvents] = useState(null);

  if (eventData !== seenEvents) {
    setSeenEvents(eventData);
    if (Array.isArray(eventData)) {
      setEvents([...eventData].sort(compareEvents));
    }
  }

  if (workloadError) return <ErrorMessage error={workloadError} />;
  if (!workload) return <CircularProgress />;

  return (
    <Paper style={{ padding: "16px", marginTop: "20px", alignContent: "left", alignItems: "left" }}>
      <Box sx={{ display: "flex", flexWrap: "wrap", alignItems: "center", gap: 1, mb: 1 }}>
        <Typography variant="h4" sx={{ flex: "1 1 auto", overflowWrap: "anywhere" }}>
          Workload Detail: {namespace}/{workloadName}
        </Typography>
        <ViewYamlButton resourceType="workload" resourceName={workloadName} namespace={namespace} />
      </Box>
      <WorkloadOutcome workload={workload} />
      <WorkloadEvictions evictions={workload.status?.schedulingStats?.evictions} />
      <Grid container spacing={2}>
        <Grid item xs={12} sm={6}>
          <Typography variant="body1">
            <strong>Queue Name:</strong>
            <Link to={`/local-queue/${namespace}/${workload.spec?.queueName}`}>
              {workload.spec?.queueName}
            </Link>
            {" → "}
            {workload.clusterQueueName && workload.clusterQueueName !== "Unknown" ? (
              <Link to={`/cluster-queue/${workload.clusterQueueName}`}>
                {workload.clusterQueueName}
              </Link>
            ) : (
              "Unknown"
            )}
          </Typography>
          <Typography variant="body1">
            <strong>Priority:</strong> {workload.spec?.priority || "N/A"}
          </Typography>
          <Typography variant="body1">
            <strong>Priority Class Name:</strong> {workload.spec?.priorityClassName || "N/A"}
          </Typography>
        </Grid>
        <Grid item xs={12} sm={6}>
          <Typography variant="body1">
            <strong>Owner Reference:</strong>
          </Typography>
          <Typography variant="body2">
            API Version: {workload.metadata?.ownerReferences?.[0]?.apiVersion || "N/A"}
          </Typography>
          <Typography variant="body2">
            Kind: {workload.metadata?.ownerReferences?.[0]?.kind || "N/A"}
          </Typography>
          <Typography variant="body2">
            Name: {workload.metadata?.ownerReferences?.[0]?.name || "N/A"}
          </Typography>
          <Typography variant="body2">
            UID: {workload.metadata?.ownerReferences?.[0]?.uid || "N/A"}
          </Typography>
        </Grid>
        <Grid item xs={12}>
          <Typography variant="body1">
            <strong>Pod Sets Count:</strong> {workload.spec?.podSets?.length ?? "N/A"}
          </Typography>
          <Typography variant="body1">
            <strong>Pod Count:</strong> {podCount(workload) ?? "N/A"}
          </Typography>
        </Grid>
      </Grid>

      <WorkloadQuota workload={workload} />

      <Typography variant="h5" gutterBottom style={{ marginTop: "20px" }}>
        Events
      </Typography>

      {eventError ? (
        <Typography color="error">{eventError}</Typography>
      ) : events === null ? (
        <Typography color="text.secondary" role="status">
          Loading events…
        </Typography>
      ) : events.length === 0 ? (
        <Typography color="text.secondary">
          No Kubernetes events are currently available for this workload. Older events may have
          expired.
        </Typography>
      ) : (
        <TableContainer component={Paper}>
          <Table>
            <TableHead>
              <TableRow>
                <TableCell>Timestamp</TableCell>
                <TableCell>Type</TableCell>
                <TableCell>Reason</TableCell>
                <TableCell>Message</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {events.map((event) => (
                <TableRow key={event.metadata?.uid}>
                  <TableCell>{formatEventTimestamp(getEventTimestamp(event))}</TableCell>
                  <TableCell>{event.type}</TableCell>
                  <TableCell>{event.reason}</TableCell>
                  <TableCell>{event.message}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </TableContainer>
      )}
    </Paper>
  );
};

export default WorkloadDetail;
