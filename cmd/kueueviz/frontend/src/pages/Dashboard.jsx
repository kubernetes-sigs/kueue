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
  Grid,
  Paper,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
  Tooltip,
  Typography,
  IconButton,
  Collapse,
  FormControl,
  MenuItem,
  Select,
  TablePagination,
  LinearProgress,
  FormHelperText,
} from "@mui/material";
import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Link } from "react-router-dom";
import { toast, ToastContainer } from "react-toastify";
import KeyboardArrowDownIcon from "@mui/icons-material/KeyboardArrowDown";
import KeyboardArrowUpIcon from "@mui/icons-material/KeyboardArrowUp";
import useWebSocket from "../hooks/useWebSocket";
import { useAuth } from "../context/AuthContext";
import "../App.css";
import { AccessTime, CheckCircle } from "@mui/icons-material";
import ErrorMessage, { errorToString } from "../components/ErrorMessage";
import UsageBar, { aggregateResourceForQueue, discoverResourceNames } from "../components/UsageBar";
import UnschedulablePodStatus from "../components/UnschedulablePodStatus";
import { pendingPodSchedulingCondition, podCount } from "../utils/workloadStatus";
import { WorkloadConditionType } from "../types";

// Matches the preemptor workload UID in an eviction message, which Kueue
// writes as "(UID: <workload-uid>, JobUID: <job-uid>)".
export const PREEMPTOR_UID_PATTERN = /\(UID: ([0-9a-fA-F-]+)/;

// splitPreemptionMessage splits an eviction message into text segments. The
// preemptor UID segment keeps its "(UID: " prefix and gets a link target when
// the preemptor is a known workload.
export const splitPreemptionMessage = (message, workloadsByUid) =>
  message.split(PREEMPTOR_UID_PATTERN).map((part, index) => {
    // split puts the captured UID at odd indices.
    if (index % 2 === 0) {
      return { text: part };
    }
    const target = workloadsByUid[part];
    return target
      ? { text: `(UID: ${part}`, to: `/workload/${target}` }
      : { text: `(UID: ${part}` };
  });

// workloadKey identifies a workload row. Names are only unique within a
// namespace, and the dashboard can list workloads from all namespaces.
export const workloadKey = (workload) =>
  `${workload.metadata?.namespace}/${workload.metadata?.name}`;

// Only the subscription remounts when a page changes. The dashboard shell and
// notifications keep their state while the next snapshot is loading.
const DashboardSubscription = ({ url, onSnapshot }) => {
  const { data, error } = useWebSocket(url);
  useEffect(() => {
    if (data || error) onSnapshot({ url, data, error });
  }, [url, data, error, onSnapshot]);
  return null;
};

const Dashboard = () => {
  const { token } = useAuth();
  // Retained snapshots and notification history must not cross identities.
  return <DashboardView key={token || ""} />;
};

const DashboardView = () => {
  const [expandedRows, setExpandedRows] = useState({});
  const [expandAll, setExpandAll] = useState(false);
  const [selectedNamespace, setSelectedNamespace] = useState("");
  const [page, setPage] = useState(0);
  const [pageSize, setPageSize] = useState(25);
  const [snapshot, setSnapshot] = useState(null);
  const [kueueData, setKueueData] = useState(null);
  const notifiedPreemptionsRef = useRef(new Map());
  const onSnapshot = useCallback((next) => {
    setSnapshot(next);
    if (next.data) setKueueData(next.data);
  }, []);

  const { data: namespacesData, error: namespacesError } = useWebSocket("/ws/namespaces");
  const namespaces = useMemo(
    () => [...(namespacesData?.namespaces || [])].sort(),
    [namespacesData]
  );
  const params = new URLSearchParams({ page: String(page), pageSize: String(pageSize) });
  if (selectedNamespace) params.set("namespace", selectedNamespace);
  const dashboardUrl = `/ws/workloads/dashboard?${params}`;
  const subscription = (
    <DashboardSubscription key={dashboardUrl} url={dashboardUrl} onSnapshot={onSnapshot} />
  );
  const loading = snapshot?.url !== dashboardUrl;
  const kueueError = !loading && snapshot?.error;
  const hasData = !!kueueData && !kueueError;
  const queues = hasData ? kueueData.queues || [] : [];
  const clusterQueues = hasData ? kueueData.clusterQueues || [] : [];
  const pagination = hasData ? kueueData.workloads?.pagination : undefined;
  const workloads = useMemo(() => {
    const items = hasData ? kueueData.workloads?.items || [] : [];
    if (pagination) return items;
    // Legacy backends return cache order, which can change on every update.
    return [...items].sort(
      (a, b) =>
        (a.metadata?.namespace || "").localeCompare(b.metadata?.namespace || "") ||
        (a.metadata?.name || "").localeCompare(b.metadata?.name || "")
    );
  }, [hasData, kueueData, pagination]);
  const workloadsByUid = hasData ? kueueData.workloads?.workloads_by_uid || {} : {};
  const totalCount = pagination?.totalCount ?? workloads.length;
  const finishedCount =
    kueueData?.workloads?.finishedCount ??
    workloads.filter((workload) =>
      workload.status?.conditions?.some(
        (condition) =>
          condition.type === WorkloadConditionType.Finished && condition.status === "True"
      )
    ).length;

  const showPage = (index) => {
    setPage(index);
    setExpandedRows({});
    setExpandAll(false);
  };

  if (!loading && pagination && pagination.page !== page) {
    // The backend clamps the page when live deletions remove the requested one.
    showPage(pagination.page);
  }

  useEffect(() => {
    const preemptions =
      kueueData?.workloads?.preemptions ??
      (kueueData?.workloads?.items || [])
        .filter((workload) => workload.preemption?.preempted)
        .map((workload) => ({
          uid: workload.metadata?.uid || workloadKey(workload),
          name: workload.metadata?.name,
          reason: workload.preemption.reason,
          lastTransitionTime: workload.status?.conditions?.find(
            (condition) => condition.type === WorkloadConditionType.Preempted
          )?.lastTransitionTime,
        }));
    preemptions.forEach((preemption) => {
      const transition = `${preemption.lastTransitionTime || ""}:${preemption.reason}`;
      if (notifiedPreemptionsRef.current.get(preemption.uid) === transition) return;
      notifiedPreemptionsRef.current.set(preemption.uid, transition);
      toast.error(`Workload ${preemption.name} was preempted: ${preemption.reason}`, {
        toastId: `${preemption.uid}:${transition}`,
      });
    });
  }, [kueueData]);

  const toggleRow = (key) => {
    setExpandedRows((prevExpandedRows) => ({
      ...prevExpandedRows,
      [key]: !prevExpandedRows[key],
    }));
  };

  const toggleExpandAll = () => {
    const newExpandAll = !expandAll;
    setExpandAll(newExpandAll);
    const newExpandedRows = {};
    workloads.forEach((workload) => {
      newExpandedRows[workloadKey(workload)] = newExpandAll;
    });
    setExpandedRows(newExpandedRows);
  };

  const formatPreemptedTextWithTooltip = (preemptedCondition) => {
    if (!preemptedCondition) return "";

    const preemptedText = `${preemptedCondition.type}: ${preemptedCondition.message || ""}`;

    return (
      <Tooltip
        title={splitPreemptionMessage(preemptedText, workloadsByUid).map((segment, index) =>
          // Segments are re-split from a string, so their index is their identity.
          segment.to ? (
            // eslint-disable-next-line @eslint-react/no-array-index-key
            <Link key={index} to={segment.to}>
              {segment.text}
            </Link>
          ) : (
            // eslint-disable-next-line @eslint-react/no-array-index-key
            <span key={index}>{segment.text}</span>
          )
        )}
        arrow
      >
        {preemptedCondition.type}
      </Tooltip>
    );
  };

  if (!snapshot)
    return (
      <>
        {subscription}
        <Typography variant="h6">Loading...</Typography>
      </>
    );

  return (
    <>
      {subscription}
      <ToastContainer />
      <Paper className="parentContainer">
        <Grid container spacing={4} className="parentContainer">
          <Grid item xs={12} sm={6} md={4}>
            <Paper elevation={3} className="tableContainerWithBorder">
              <Typography variant="h6">Total Local Queues</Typography>
              <Typography variant="h3">{hasData ? queues.length : "—"}</Typography>
            </Paper>
          </Grid>

          <Grid item xs={12} sm={6} md={4}>
            <Paper elevation={3} className="tableContainerWithBorder">
              <Typography variant="h6">Total Workloads</Typography>
              <Typography variant="h3">{hasData ? totalCount : "—"}</Typography>
            </Paper>
          </Grid>

          <Grid item xs={12} sm={6} md={4} className="parentContainer">
            <Paper elevation={3} className="tableContainerWithBorder">
              <Typography variant="h6">Completed Workloads</Typography>
              <Typography variant="h3">{hasData ? finishedCount : "—"}</Typography>
            </Paper>
          </Grid>
        </Grid>

        {/* Per-Cohort Resource Utilization */}
        {clusterQueues.length > 0 &&
          (() => {
            const cohortMap = {};
            clusterQueues.forEach((cq) => {
              const cohort = cq.cohort || "";
              if (!cohortMap[cohort]) cohortMap[cohort] = [];
              cohortMap[cohort].push(cq);
            });

            const resourceNames = discoverResourceNames(clusterQueues);
            if (resourceNames.length === 0) return null;

            const cohortNames = Object.keys(cohortMap).sort((a, b) => {
              if (a === "") return 1;
              if (b === "") return -1;
              return a.localeCompare(b);
            });

            return (
              <>
                <Typography variant="h5" gutterBottom style={{ marginTop: "20px" }}>
                  Resource Utilization by Cohort
                </Typography>
                <TableContainer component={Paper} className="tableContainerWithBorder">
                  <Table size="small">
                    <TableHead>
                      <TableRow>
                        <TableCell>Cohort</TableCell>
                        <TableCell>Queues</TableCell>
                        {resourceNames.map((r) => (
                          <TableCell key={r} sx={{ minWidth: 160 }}>
                            {r}
                          </TableCell>
                        ))}
                      </TableRow>
                    </TableHead>
                    <TableBody>
                      {cohortNames.map((cohortName) => {
                        const cqs = cohortMap[cohortName];
                        return (
                          <TableRow key={cohortName || "__standalone__"}>
                            <TableCell>
                              {cohortName ? (
                                <Link to={`/cohort/${cohortName}`}>{cohortName}</Link>
                              ) : (
                                <em>Standalone</em>
                              )}
                            </TableCell>
                            <TableCell>{cqs.length}</TableCell>
                            {resourceNames.map((resName) => {
                              let usage = 0,
                                quota = 0;
                              cqs.forEach((cq) => {
                                const r = aggregateResourceForQueue(cq, resName);
                                usage += r.usage;
                                quota += r.quota;
                              });
                              return (
                                <TableCell key={resName}>
                                  {quota > 0 || usage > 0 ? (
                                    <UsageBar usage={usage} quota={quota} label={resName} compact />
                                  ) : (
                                    "-"
                                  )}
                                </TableCell>
                              );
                            })}
                          </TableRow>
                        );
                      })}
                    </TableBody>
                  </Table>
                </TableContainer>
              </>
            );
          })()}

        <Typography variant="h5" gutterBottom style={{ marginTop: "20px" }}>
          Workloads
        </Typography>

        <TableContainer
          component={Paper}
          className="tableContainerWithBorder"
          sx={{ position: "relative" }}
          aria-busy={loading}
        >
          {loading && (
            <LinearProgress
              aria-label="Loading workloads"
              sx={{ position: "absolute", top: 0, left: 0, right: 0 }}
            />
          )}
          <Table>
            <TableHead>
              <TableRow>
                <TableCell className="icon-column">
                  <IconButton variant="contained" color="primary" onClick={toggleExpandAll}>
                    {expandAll ? <KeyboardArrowUpIcon /> : <KeyboardArrowDownIcon />}
                  </IconButton>
                </TableCell>
                <TableCell className="name-column">
                  <div style={{ display: "flex", alignItems: "center", gap: "4px" }}>
                    <span>Namespace</span>
                    <FormControl variant="standard" size="small">
                      <Select
                        value={selectedNamespace}
                        onChange={(e) => {
                          setSelectedNamespace(e.target.value);
                          showPage(0);
                        }}
                        inputProps={{ "aria-label": "Filter by namespace" }}
                        displayEmpty
                        disableUnderline
                        renderValue={() => ""}
                        style={{
                          width: "20px",
                          minWidth: "20px",
                          "& .MuiSelect-select": {
                            padding: "0px",
                            paddingRight: "16px !important",
                            minHeight: "unset",
                          },
                        }}
                        IconComponent={(props) => (
                          <KeyboardArrowDownIcon
                            {...props}
                            style={{ fontSize: "14px", right: "2px", position: "absolute" }}
                          />
                        )}
                      >
                        <MenuItem value="">All</MenuItem>
                        {namespaces.map((namespace) => (
                          <MenuItem key={namespace} value={namespace}>
                            {namespace}
                          </MenuItem>
                        ))}
                      </Select>
                      {namespacesError && (
                        <FormHelperText error role="alert">
                          {errorToString(namespacesError)}
                        </FormHelperText>
                      )}
                    </FormControl>
                  </div>
                </TableCell>
                <TableCell className="name-column">Name</TableCell>
                <TableCell className="pods-count-column">Pods Count</TableCell>
                <TableCell className="status-column">Status</TableCell>
                <TableCell className="queue-name-column">Queue Name</TableCell>
                <TableCell className="admission-status-column">Admission Status</TableCell>
                <TableCell className="cluster-queue-column">Cluster Queue Admission</TableCell>
                <TableCell className="preempted-column">Preemption</TableCell>
                <TableCell className="priority-column">Priority</TableCell>
                <TableCell className="priority-class-column">Priority Class Name</TableCell>
              </TableRow>
            </TableHead>
            <TableBody sx={{ opacity: loading ? 0.45 : 1 }} inert={loading}>
              {kueueError && (
                <TableRow>
                  <TableCell colSpan={11}>
                    <ErrorMessage error={kueueError} />
                  </TableCell>
                </TableRow>
              )}
              {workloads.map((workload) => {
                const workloadPodCount = podCount(workload) || 0;
                const isExpanded = expandedRows[workloadKey(workload)];
                const pods = workload.pods || [];

                const preemptedCondition = workload.status?.conditions?.find(
                  (cond) => cond.reason === "Preempted" && cond.status === "True"
                );
                // Determine Finished status
                const finishedCondition = workload.status?.conditions?.find(
                  (cond) => cond.type === WorkloadConditionType.Finished && cond.status === "True"
                );
                const statusIcon = finishedCondition ? (
                  <CheckCircle style={{ color: "green" }} />
                ) : (
                  <AccessTime style={{ color: "orange" }} />
                );
                return (
                  <React.Fragment key={workloadKey(workload)}>
                    <TableRow>
                      <TableCell className="icon-column">
                        <IconButton onClick={() => toggleRow(workloadKey(workload))}>
                          {isExpanded ? <KeyboardArrowUpIcon /> : <KeyboardArrowDownIcon />}
                        </IconButton>
                      </TableCell>
                      <TableCell className="name-column">{workload.metadata.namespace}</TableCell>
                      <TableCell className="name-column">
                        <Link
                          to={`/workload/${workload.metadata.namespace}/${workload.metadata.name}`}
                        >
                          {workload.metadata.name}
                        </Link>
                      </TableCell>
                      <TableCell className="pods-count-column">{workloadPodCount}</TableCell>
                      <TableCell className="status-column">
                        <UnschedulablePodStatus workload={workload}>
                          {statusIcon}
                        </UnschedulablePodStatus>
                      </TableCell>
                      <TableCell className="queue-name-column">
                        <Link
                          to={`/local-queue/${workload.metadata.namespace}/${workload.spec.queueName}`}
                        >
                          {workload.spec.queueName}
                        </Link>
                      </TableCell>
                      <TableCell className="admission-status-column">
                        {(() => {
                          const admittedCondition = workload.status?.conditions?.find(
                            (cond) => cond.type === WorkloadConditionType.Admitted
                          );
                          const admissionStatus =
                            admittedCondition && admittedCondition.status === "True"
                              ? ""
                              : "Not admitted:";
                          return `${admissionStatus} ${admittedCondition?.reason || "N/A"}`;
                        })()}
                      </TableCell>
                      <TableCell className="cluster-queue-column">
                        {workload.status?.admission?.clusterQueue ? (
                          <Link to={`/cluster-queue/${workload.status.admission.clusterQueue}`}>
                            {workload.status.admission.clusterQueue}
                          </Link>
                        ) : (
                          "N/A"
                        )}
                      </TableCell>
                      <TableCell className="preempted-column">
                        {formatPreemptedTextWithTooltip(preemptedCondition)}
                      </TableCell>
                      <TableCell className="priority-column">
                        {workload.spec.priority || "N/A"}
                      </TableCell>
                      <TableCell className="priority-class-column">
                        {workload.spec.priorityClassName || "N/A"}
                      </TableCell>
                    </TableRow>
                    <TableRow>
                      <TableCell colSpan={12} style={{ paddingBottom: 0, paddingTop: 0 }}>
                        <Collapse in={isExpanded} timeout="auto" unmountOnExit>
                          <Table size="small">
                            <TableHead>
                              <TableRow>
                                <TableCell className="icon-column"></TableCell>
                                <TableCell className="tree-indicator-column">|</TableCell>
                                <TableCell className="pod-name-column">Pod Name</TableCell>
                                <TableCell className="pod-status-column">Status</TableCell>
                                <TableCell className="pod-reason-column">Pending Reason</TableCell>
                                <TableCell className=""></TableCell>
                              </TableRow>
                            </TableHead>
                            <TableBody>
                              {pods.map((pod) => {
                                const podPhase = pod.status?.phase;
                                const pendingCondition = pendingPodSchedulingCondition(pod);
                                return (
                                  <TableRow key={pod.name}>
                                    <TableCell className="icon-column"></TableCell>
                                    <TableCell className="tree-indicator-column">
                                      <span style={{ color: "#888" }}>⎯</span>
                                    </TableCell>
                                    <TableCell className="pod-name-column">{pod.name}</TableCell>
                                    <TableCell className="pod-status-column">{podPhase}</TableCell>
                                    <TableCell className="pod-reason-column">
                                      {pendingCondition ? (
                                        <Tooltip
                                          title={`${pendingCondition.reason}: ${pendingCondition.message}`}
                                        >
                                          <Typography color="error">
                                            {pendingCondition.reason}
                                          </Typography>
                                        </Tooltip>
                                      ) : (
                                        "N/A"
                                      )}
                                    </TableCell>
                                    <TableCell className="pod-name-column"></TableCell>
                                    <TableCell className="pod-name-column"></TableCell>
                                    <TableCell className="pod-name-column"></TableCell>
                                  </TableRow>
                                );
                              })}
                            </TableBody>
                          </Table>
                        </Collapse>
                      </TableCell>
                    </TableRow>
                  </React.Fragment>
                );
              })}
            </TableBody>
          </Table>
        </TableContainer>
        {pagination && (
          <TablePagination
            disabled={loading || !!kueueError}
            component="div"
            count={totalCount}
            page={pagination.page}
            rowsPerPage={pagination.pageSize}
            rowsPerPageOptions={[25, 50, 100]}
            onPageChange={(_, nextPage) => showPage(nextPage)}
            onRowsPerPageChange={(event) => {
              setPageSize(Number(event.target.value));
              showPage(0);
            }}
          />
        )}
      </Paper>
    </>
  );
};

export default Dashboard;
