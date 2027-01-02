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

import { memo, useMemo, useState } from "react";
import { useParams, Link } from "react-router-dom";
import {
  Typography,
  Paper,
  CircularProgress,
  Grid,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TablePagination,
  TableRow,
  Box,
  Chip,
} from "@mui/material";
import useWebSocket from "../hooks/useWebSocket";
import "../App.css";
import ErrorMessage from "../components/ErrorMessage";
import { podCount } from "../utils/workloadStatus";
import { expandTopologyAssignmentWindow } from "../utils/topologyAssignment";

export const TOPOLOGY_PAGE_SIZE = 25;

const TopologyAssignmentCell = memo(({ topologyAssignment }) => {
  const [page, setPage] = useState(0);

  const { levels, rows, totalRows, effectivePage } = useMemo(() => {
    const first = expandTopologyAssignmentWindow(topologyAssignment, {
      offset: page * TOPOLOGY_PAGE_SIZE,
      limit: TOPOLOGY_PAGE_SIZE,
    });
    if (first.totalRows === 0) {
      return { ...first, effectivePage: 0 };
    }
    const maxPage = Math.max(0, Math.ceil(first.totalRows / TOPOLOGY_PAGE_SIZE) - 1);
    if (page <= maxPage) {
      return { ...first, effectivePage: page };
    }
    const clamped = expandTopologyAssignmentWindow(topologyAssignment, {
      offset: maxPage * TOPOLOGY_PAGE_SIZE,
      limit: TOPOLOGY_PAGE_SIZE,
    });
    return { ...clamped, effectivePage: maxPage };
  }, [topologyAssignment, page]);

  if (effectivePage !== page) {
    setPage(effectivePage);
  }

  if (totalRows === 0) {
    return "-";
  }

  const seenLabels = new Map();
  const keyedRows = rows.map((row) => {
    const label = levels.map((level, lvlIdx) => `${level}=${row.values[lvlIdx]}`).join(", ");
    const occurrence = (seenLabels.get(label) ?? 0) + 1;
    seenLabels.set(label, occurrence);
    return { row, label, key: occurrence === 1 ? label : `${label}#${occurrence}` };
  });

  return (
    <Box sx={{ display: "flex", flexDirection: "column", gap: 0.5 }}>
      {keyedRows.map(({ row, label, key }) => (
        <Typography variant="body2" key={key}>
          {label} ({row.count})
        </Typography>
      ))}
      {totalRows > TOPOLOGY_PAGE_SIZE && (
        <TablePagination
          component="div"
          count={totalRows}
          page={effectivePage}
          rowsPerPage={TOPOLOGY_PAGE_SIZE}
          rowsPerPageOptions={[]}
          onPageChange={(_, nextPage) => setPage(nextPage)}
          size="small"
        />
      )}
    </Box>
  );
});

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

const WorkloadDetail = () => {
  const { namespace, workloadName } = useParams();
  const workloadUrl = `/ws/workload/${namespace}/${workloadName}`;
  const eventsUrl = `/ws/workload/${namespace}/${workloadName}/events`;

  const { data: workload, error: workloadError } = useWebSocket(workloadUrl);
  const { data: eventData, error: eventError } = useWebSocket(eventsUrl);

  const [events, setEvents] = useState([]);
  const [seenEvents, setSeenEvents] = useState(null);

  if (eventData !== seenEvents) {
    setSeenEvents(eventData);
    if (Array.isArray(eventData)) {
      setEvents([...eventData].sort(compareEvents));
    }
  }

  const podSetCounts = useMemo(
    () =>
      new Map(
        (workload?.spec?.podSets || [])
          .filter((ps) => ps?.name != null)
          .map((ps) => [ps.name, ps.count])
      ),
    [workload]
  );

  if (workloadError) return <ErrorMessage error={workloadError} />;
  if (!workload) return <CircularProgress />;

  return (
    <Paper style={{ padding: "16px", marginTop: "20px", alignContent: "left", alignItems: "left" }}>
      <Typography variant="h4" gutterBottom>
        Workload Detail: {namespace}/{workloadName}
      </Typography>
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

      <Typography variant="h5" gutterBottom style={{ marginTop: "20px" }}>
        Pod Set Assignments
      </Typography>
      {workload.status?.admission?.podSetAssignments?.length > 0 ? (
        <TableContainer component={Paper}>
          <Table size="small">
            <TableHead>
              <TableRow>
                <TableCell>Pod Set</TableCell>
                <TableCell>Count</TableCell>
                <TableCell>Flavors</TableCell>
                <TableCell>Topology Assignment</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {workload.status.admission.podSetAssignments.map((assignment) => {
                const flavorEntries = Object.entries(assignment.flavors || {});
                const assignmentCount =
                  assignment.count ??
                  (assignment.name != null ? podSetCounts.get(assignment.name) : undefined) ??
                  "N/A";
                return (
                  <TableRow key={assignment.name}>
                    <TableCell>{assignment.name}</TableCell>
                    <TableCell>{assignmentCount}</TableCell>
                    <TableCell>
                      {flavorEntries.length > 0 ? (
                        <Box sx={{ display: "flex", flexDirection: "column", gap: 0.5 }}>
                          {flavorEntries.map(([resName, flavorName]) => (
                            <span key={resName}>
                              {resName}:{" "}
                              <Link to={`/resource-flavor/${flavorName}`}>{flavorName}</Link>
                            </span>
                          ))}
                        </Box>
                      ) : (
                        "-"
                      )}
                    </TableCell>
                    <TableCell>
                      <TopologyAssignmentCell topologyAssignment={assignment.topologyAssignment} />
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        </TableContainer>
      ) : (
        <Typography variant="body2" sx={{ color: "text.secondary" }}>
          None
        </Typography>
      )}

      <Typography variant="h5" gutterBottom style={{ marginTop: "20px" }}>
        Admission Checks
      </Typography>
      {workload.status?.admissionChecks?.length > 0 ? (
        <TableContainer component={Paper}>
          <Table size="small">
            <TableHead>
              <TableRow>
                <TableCell>Name</TableCell>
                <TableCell>State</TableCell>
                <TableCell>Retry Count</TableCell>
                <TableCell>Message</TableCell>
                <TableCell>Last Transition</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {workload.status.admissionChecks.map((check) => (
                <TableRow key={check.name}>
                  <TableCell>
                    <Link to={`/admission-check/${check.name}`}>{check.name}</Link>
                  </TableCell>
                  <TableCell>
                    <Chip
                      label={check.state || "Unknown"}
                      size="small"
                      color={
                        check.state === "Ready"
                          ? "success"
                          : check.state === "Rejected"
                            ? "error"
                            : "default"
                      }
                      variant="outlined"
                    />
                  </TableCell>
                  <TableCell>{check.retryCount ?? 0}</TableCell>
                  <TableCell>{check.message || "-"}</TableCell>
                  <TableCell>{formatEventTimestamp(check.lastTransitionTime)}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </TableContainer>
      ) : (
        <Typography variant="body2" sx={{ color: "text.secondary" }}>
          None
        </Typography>
      )}

      <Typography variant="h5" gutterBottom style={{ marginTop: "20px" }}>
        Conditions
      </Typography>
      {workload.status?.conditions?.length > 0 ? (
        <TableContainer component={Paper}>
          <Table size="small">
            <TableHead>
              <TableRow>
                <TableCell>Type</TableCell>
                <TableCell>Status</TableCell>
                <TableCell>Reason</TableCell>
                <TableCell>Message</TableCell>
                <TableCell>Last Transition</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {workload.status.conditions.map((cond) => (
                <TableRow key={cond.type}>
                  <TableCell>{cond.type}</TableCell>
                  <TableCell>{cond.status}</TableCell>
                  <TableCell>{cond.reason || "-"}</TableCell>
                  <TableCell>{cond.message || "-"}</TableCell>
                  <TableCell>{formatEventTimestamp(cond.lastTransitionTime)}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </TableContainer>
      ) : (
        <Typography variant="body2" sx={{ color: "text.secondary" }}>
          None
        </Typography>
      )}

      <Typography variant="h5" gutterBottom style={{ marginTop: "20px" }}>
        Events
      </Typography>

      {eventError ? (
        <Typography color="error">{eventError}</Typography>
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
