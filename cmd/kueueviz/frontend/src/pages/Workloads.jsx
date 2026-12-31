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

import {
  Alert,
  CircularProgress,
  FormControl,
  InputLabel,
  MenuItem,
  Paper,
  Select,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
  Tooltip,
  Typography,
  Box,
} from "@mui/material";
import React, { useState } from "react";
import { Link } from "react-router-dom";
import "react-toastify/dist/ReactToastify.css";
import useWebSocket from "../hooks/useWebSocket";
import "../App.css";
import ErrorMessage from "../components/ErrorMessage";
import WebSocketSubscription from "../components/WebSocketSubscription";
import UnschedulablePodStatus from "../components/UnschedulablePodStatus";
import ViewYamlButton from "../components/ViewYamlButton";
import {
  getPreemptionReason,
  getWorkloadStatus,
  hasTrueCondition,
  podCount,
} from "../utils/workloadStatus";
import { WorkloadConditionType } from "../types";

const Workloads = () => {
  const [selectedNamespace, setSelectedNamespace] = useState("");
  const [snapshot, setSnapshot] = useState(null);

  // Fetch namespaces from our new endpoint
  const { data: namespacesData, error: namespacesError } = useWebSocket("/ws/namespaces");
  const namespaces = React.useMemo(() => {
    return namespacesData?.namespaces || [];
  }, [namespacesData]);

  // Fetch workloads with namespace filter
  const workloadsUrl = selectedNamespace
    ? `/ws/workloads?${new URLSearchParams({ includePodCounts: "true", namespace: selectedNamespace })}`
    : "/ws/workloads";
  const current = snapshot?.url === workloadsUrl ? snapshot : null;
  const workloadsData = current?.data ?? null;

  const workloads = React.useMemo(() => {
    return workloadsData?.workloads?.items || [];
  }, [workloadsData]);

  const error = current?.error || namespacesError;

  // Group workloads by namespace
  const workloadsByNamespace = workloads.reduce((acc, workload) => {
    const namespace = workload.metadata.namespace;
    if (!acc[namespace]) {
      acc[namespace] = [];
    }
    acc[namespace].push(workload);
    return acc;
  }, {});

  return (
    <Paper className="parentContainer">
      <WebSocketSubscription key={workloadsUrl} url={workloadsUrl} onSnapshot={setSnapshot} />
      {/* Display a table with workload details */}
      <Typography variant="h5" gutterBottom style={{ marginTop: "20px" }}>
        Workloads
      </Typography>

      {/* Namespace filter dropdown */}
      <FormControl variant="outlined" style={{ minWidth: 200, marginBottom: "20px" }}>
        <InputLabel id="namespace-select-label">Filter by Namespace</InputLabel>
        <Select
          labelId="namespace-select-label"
          value={selectedNamespace}
          onChange={(e) => {
            setSnapshot(null);
            setSelectedNamespace(e.target.value);
          }}
          label="Filter by Namespace"
        >
          <MenuItem value="">All Namespaces</MenuItem>
          {namespaces.map((namespace) => (
            <MenuItem key={namespace} value={namespace}>
              {namespace}
            </MenuItem>
          ))}
        </Select>
      </FormControl>

      {workloadsData?.podCountsOmitted && (
        <Alert severity="info">Pod scheduling counts are unavailable for this namespace.</Alert>
      )}
      {error ? (
        <ErrorMessage error={error} />
      ) : workloadsData === null ? (
        <Box display="flex" justifyContent="center" my={4}>
          <CircularProgress />
        </Box>
      ) : workloads.length === 0 ? (
        <Alert severity="info">
          {selectedNamespace === ""
            ? "No workloads found in any namespace."
            : `No workloads found in namespace "${selectedNamespace}". Ready to monitor when workloads are submitted!`}
        </Alert>
      ) : (
        <TableContainer component={Paper} className="tableContainerWithBorder">
          <Table>
            <TableHead>
              <TableRow>
                <TableCell>Namespace</TableCell>
                <TableCell>Name</TableCell>
                <TableCell>Queue Name</TableCell>
                <TableCell>Status</TableCell>
                <TableCell>Preempted</TableCell>
                <TableCell>Preemption Reason</TableCell>
                <TableCell>Priority</TableCell>
                <TableCell>Priority Class Name</TableCell>
                <TableCell align="right">Actions</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {Object.entries(workloadsByNamespace).flatMap(([namespace, workloads]) =>
                workloads.map((workload, index) => (
                  <TableRow key={`${namespace}/${workload.metadata.name}`}>
                    {index === 0 && <TableCell rowSpan={workloads.length}>{namespace}</TableCell>}
                    <TableCell>
                      <Tooltip
                        title={
                          <div>
                            <div>
                              <strong>Pod Sets Count:</strong>{" "}
                              {workload.spec?.podSets?.length ?? "N/A"}
                            </div>
                            <div>
                              <strong>Pod Count:</strong> {podCount(workload) ?? "N/A"}
                            </div>
                            <div>
                              <strong>
                                Owner Reference:{" "}
                                {workload.metadata?.ownerReferences?.[0]?.uid || "N/A"}
                              </strong>
                            </div>
                            <div>
                              API Version:{" "}
                              {workload.metadata?.ownerReferences?.[0]?.apiVersion || "N/A"}
                            </div>
                            <div>
                              Kind: {workload.metadata?.ownerReferences?.[0]?.kind || "N/A"}
                            </div>
                            <div>
                              Name: {workload.metadata?.ownerReferences?.[0]?.name || "N/A"}
                            </div>
                          </div>
                        }
                        arrow
                      >
                        <Link
                          to={`/workload/${workload.metadata.namespace}/${workload.metadata.name}`}
                        >
                          <span
                            style={{
                              cursor: "pointer",
                              textDecoration: "underline",
                              color: "blue",
                            }}
                          >
                            {workload.metadata.name}
                          </span>
                        </Link>
                      </Tooltip>
                    </TableCell>
                    <TableCell>
                      <Link
                        to={`/local-queue/${workload.metadata.namespace}/${workload.spec.queueName}`}
                      >
                        {workload.spec.queueName}
                      </Link>
                    </TableCell>
                    <TableCell>
                      <UnschedulablePodStatus
                        workload={workload}
                        count={workloadsData?.unschedulablePodCounts?.[workload.metadata.uid]}
                      >
                        {getWorkloadStatus(workload)}
                      </UnschedulablePodStatus>
                    </TableCell>
                    <TableCell>
                      {hasTrueCondition(workload, WorkloadConditionType.Preempted) ? "Yes" : "No"}
                    </TableCell>
                    <TableCell>{getPreemptionReason(workload) || "N/A"}</TableCell>
                    <TableCell>{workload.spec.priority}</TableCell>
                    <TableCell>{workload.spec.priorityClassName}</TableCell>
                    <TableCell align="right">
                      <Box display="flex" justifyContent="flex-end">
                        <ViewYamlButton
                          resourceType="workload"
                          resourceName={workload.metadata.name}
                          namespace={workload.metadata.namespace}
                        />
                      </Box>
                    </TableCell>
                  </TableRow>
                ))
              )}
            </TableBody>
          </Table>
        </TableContainer>
      )}
    </Paper>
  );
};

export default Workloads;
