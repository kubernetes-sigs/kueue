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
  Box,
  Chip,
  CircularProgress,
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
  Switch,
  FormControlLabel,
} from "@mui/material";
import React, { useState } from "react";
import { useParams, Link } from "react-router-dom";
import useWebSocket from "./useWebSocket";
import "./App.css";
import ErrorMessage from "./ErrorMessage";
import UsageBar, { toNumber, formatResourceValue, computeEffectiveQuota } from "./UsageBar";

const ClusterQueueDetail = () => {
  const { clusterQueueName } = useParams();
  const url = `/ws/cluster-queue/${clusterQueueName}`;
  const { data: clusterQueueData, error } = useWebSocket(url);

  const [showReservation, setShowReservation] = useState(false);

  const clusterQueue = React.useMemo(() => {
    if (!clusterQueueData) return null;
    const sorted = { ...clusterQueueData };
    if (sorted.queues) {
      sorted.queues = [...sorted.queues].sort((a, b) => (a.name || "").localeCompare(b.name || ""));
    }
    return sorted;
  }, [clusterQueueData]);

  if (error) return <ErrorMessage error={error} />;

  if (!clusterQueue) {
    return (
      <Paper className="parentContainer">
        <Typography variant="h6">Loading...</Typography>
        <CircularProgress />
      </Paper>
    );
  }

  return (
    <Paper className="parentContainer">
      <Typography variant="h4" gutterBottom>
        Cluster Queue Detail: {clusterQueueName}
      </Typography>

      <Grid container spacing={2}>
        <Grid item xs={12} sm={6}>
          <Typography variant="body1">
            <strong>Name:</strong> {clusterQueue.metadata?.name}
          </Typography>
          <Typography variant="body1">
            <strong>UID:</strong> {clusterQueue.metadata?.uid}
          </Typography>
          <Typography variant="body1">
            <strong>Creation Timestamp:</strong>{" "}
            {new Date(clusterQueue.metadata?.creationTimestamp).toLocaleString()}
          </Typography>
          <Typography variant="body1">
            <strong>Cohort:</strong>{" "}
            {clusterQueue.spec?.cohortName ? (
              <Link to={`/cohort/${clusterQueue.spec.cohortName}`}>
                {clusterQueue.spec.cohortName}
              </Link>
            ) : (
              "-"
            )}
          </Typography>
          <Typography variant="body1">
            <strong>Queueing Strategy:</strong>{" "}
            {clusterQueue.spec?.queueingStrategy || "Default (BestEffortFIFO)"}
          </Typography>
          <Typography variant="body1">
            <strong>Stop Policy:</strong> {clusterQueue.spec?.stopPolicy || "None"}
          </Typography>
        </Grid>
        <Grid item xs={12} sm={6}>
          <Typography variant="body1">
            <strong>Admitted Workloads:</strong> {clusterQueue.status?.admittedWorkloads ?? "N/A"}
          </Typography>
          <Typography variant="body1">
            <strong>Reserving Workloads:</strong> {clusterQueue.status?.reservingWorkloads ?? "N/A"}
          </Typography>
          <Typography variant="body1">
            <strong>Pending Workloads:</strong> {clusterQueue.status?.pendingWorkloads ?? "N/A"}
          </Typography>
          <Typography variant="body1">
            <strong>Fair Sharing Weight:</strong> {clusterQueue.spec?.fairSharing?.weight ?? "-"}
          </Typography>
          <Typography variant="body1">
            <strong>Weighted Share:</strong>{" "}
            {clusterQueue.status?.fairSharing?.weightedShare ?? "N/A"}
          </Typography>
        </Grid>
      </Grid>

      {/* Flavor Fungibility Section */}
      <Typography variant="h5" gutterBottom style={{ marginTop: "20px" }}>
        Flavor Fungibility
      </Typography>
      <Grid container spacing={2}>
        <Grid item xs={12} sm={6}>
          <Tooltip title="Determines whether to try the next flavor if a workload can borrow in the current one. Possible values: MayStopSearch, TryNextFlavor, Borrow.">
            <Typography variant="body1">
              <strong>When Can Borrow:</strong>{" "}
              {clusterQueue.spec?.flavorFungibility?.whenCanBorrow || "Default (MayStopSearch)"}
            </Typography>
          </Tooltip>
        </Grid>
        <Grid item xs={12} sm={6}>
          <Tooltip title="Determines whether to try the next flavor if preemption fails in the current one. Possible values: MayStopSearch, TryNextFlavor, Preempt.">
            <Typography variant="body1">
              <strong>When Can Preempt:</strong>{" "}
              {clusterQueue.spec?.flavorFungibility?.whenCanPreempt || "Default (TryNextFlavor)"}
            </Typography>
          </Tooltip>
        </Grid>
      </Grid>
      {/* Preemption Section */}
      <Typography variant="h5" gutterBottom style={{ marginTop: "20px" }}>
        Preemption Settings
      </Typography>
      <Grid container spacing={2}>
        <Grid item xs={12} sm={4}>
          <Tooltip title="Determines whether a workload can preempt workloads in the cohort using more than their quota. Possible values: Never, LowerPriority, Any.">
            <Typography variant="body1">
              <strong>Reclaim Within Cohort:</strong>{" "}
              {clusterQueue.spec?.preemption?.reclaimWithinCohort || "Not configured"}
            </Typography>
          </Tooltip>
        </Grid>
        <Grid item xs={12} sm={4}>
          <Tooltip title="Policy for borrowing within cohort. Possible values: Never, LowerPriority. Only active if reclaimWithinCohort is set.">
            <Typography variant="body1">
              <strong>Borrow Within Cohort:</strong>{" "}
              {clusterQueue.spec?.preemption?.borrowWithinCohort?.policy || "Not configured"}
            </Typography>
          </Tooltip>
        </Grid>
        <Grid item xs={12} sm={4}>
          <Tooltip title="Determines if a workload can preempt others within the same ClusterQueue. Possible values: Never, LowerPriority, LowerOrNewerEqualPriority.">
            <Typography variant="body1">
              <strong>Within ClusterQueue:</strong>{" "}
              {clusterQueue.spec?.preemption?.withinClusterQueue || "Not configured"}
            </Typography>
          </Tooltip>
        </Grid>
      </Grid>

      {/* Resource Groups — Quota vs Usage */}
      <div data-testid="resource-quotas-section">
        <Typography variant="h5" gutterBottom style={{ marginTop: "20px" }}>
          Resource Quotas & Usage
          <FormControlLabel
            control={
              <Switch
                checked={showReservation}
                onChange={(e) => setShowReservation(e.target.checked)}
                size="small"
              />
            }
            label="Show Reservation"
            sx={{ ml: 2 }}
          />
        </Typography>

        {clusterQueue.spec?.resourceGroups && clusterQueue.spec.resourceGroups.length > 0 ? (
          <TableContainer component={Paper} className="tableContainerWithBorder">
            <Table>
              <TableHead>
                <TableRow>
                  <TableCell>Flavor</TableCell>
                  <TableCell>Resource</TableCell>
                  <TableCell>Nominal Quota</TableCell>
                  <TableCell>Usage</TableCell>
                  {showReservation && <TableCell>Reservation</TableCell>}
                  <TableCell>Borrowed</TableCell>
                  <TableCell>Borrowing Limit</TableCell>
                  <TableCell>Lending Limit</TableCell>
                  <TableCell sx={{ minWidth: 200 }}>Utilization</TableCell>
                </TableRow>
              </TableHead>
              <TableBody>
                {clusterQueue.spec.resourceGroups.map((group, groupIndex) => (
                  <React.Fragment key={`resourceGroup-${groupIndex}`}>
                    {group.flavors.map((flavor) => (
                      <React.Fragment key={`${groupIndex}-${flavor.name}`}>
                        {flavor.resources?.map((resource, resourceIndex) => {
                          const usageFlavor = clusterQueue.status?.flavorsUsage?.find(
                            (f) => f.name === flavor.name
                          );
                          const usageRes = usageFlavor?.resources?.find(
                            (r) => r.name === resource.name
                          );
                          const usageVal = toNumber(usageRes?.total);
                          const borrowedVal = toNumber(usageRes?.borrowed);
                          const quotaVal = toNumber(resource.nominalQuota);
                          const resName = String(resource.name);

                          const reservationFlavor = clusterQueue.status?.flavorsReservation?.find(
                            (f) => f.name === flavor.name
                          );
                          const reservationRes = reservationFlavor?.resources?.find(
                            (r) => r.name === resource.name
                          );
                          const reservationVal = toNumber(reservationRes?.total);

                          const borrowingLimitVal = toNumber(resource.borrowingLimit);
                          const hasBorrowingLimit = resource.borrowingLimit != null;
                          const inCohort = !!clusterQueue.spec?.cohortName;
                          const unlimitedBorrowing = !hasBorrowingLimit && inCohort;
                          const r = {
                            usage: usageVal,
                            borrowed: borrowedVal,
                            quota: quotaVal,
                            borrowingLimit: hasBorrowingLimit
                              ? borrowingLimitVal
                              : inCohort
                                ? null
                                : 0,
                            unlimitedBorrowing,
                          };
                          const effectiveQuota = computeEffectiveQuota(r);

                          const formatVal = (v) => {
                            if (v === 0) return "0";
                            if (resName === "cpu")
                              return v < 1
                                ? `${Math.round(v * 1000)}m`
                                : `${parseFloat(v.toFixed(2))}`;
                            if (resName === "memory") {
                              const gi = v / (1024 * 1024 * 1024);
                              return gi >= 1
                                ? `${parseFloat(gi.toFixed(1))}Gi`
                                : `${Math.round(v / (1024 * 1024))}Mi`;
                            }
                            return `${parseFloat(v.toFixed(2))}`;
                          };

                          return (
                            <TableRow key={`${groupIndex}-${flavor.name}-${resource.name}`}>
                              {resourceIndex === 0 && (
                                <TableCell rowSpan={flavor.resources.length}>
                                  <Link to={`/resource-flavor/${flavor.name}`}>{flavor.name}</Link>
                                </TableCell>
                              )}
                              <TableCell>{resource.name}</TableCell>
                              <TableCell>{formatVal(quotaVal)}</TableCell>
                              <TableCell>{formatVal(usageVal)}</TableCell>
                              {showReservation && (
                                <TableCell>{formatVal(reservationVal)}</TableCell>
                              )}
                              <TableCell>{formatVal(borrowedVal)}</TableCell>
                              <TableCell>
                                {hasBorrowingLimit ? formatVal(borrowingLimitVal) : ""}
                              </TableCell>
                              <TableCell>
                                {resource.lendingLimit != null
                                  ? formatVal(toNumber(resource.lendingLimit))
                                  : ""}
                              </TableCell>
                              <TableCell>
                                <UsageBar
                                  usage={usageVal}
                                  borrowed={borrowedVal}
                                  quota={quotaVal}
                                  effectiveQuota={effectiveQuota}
                                  unlimitedBorrowing={unlimitedBorrowing}
                                  label={resName}
                                />
                              </TableCell>
                            </TableRow>
                          );
                        })}
                      </React.Fragment>
                    ))}
                  </React.Fragment>
                ))}
              </TableBody>
            </Table>
          </TableContainer>
        ) : (
          <Typography>No resource groups defined for this cluster queue.</Typography>
        )}
      </div>

      {/* Local Queues Section */}
      <Typography variant="h5" gutterBottom style={{ marginTop: "20px" }}>
        Local Queues Using This Cluster Queue
      </Typography>
      <TableContainer component={Paper} className="tableContainerWithBorder">
        <Table>
          <TableHead>
            <TableRow>
              <TableCell>Queue Name</TableCell>
              <TableCell>Flavor</TableCell>
              <TableCell>Resource</TableCell>
              <TableCell>Reservation</TableCell>
              <TableCell>Usage</TableCell>
            </TableRow>
          </TableHead>
          <TableBody>
            {clusterQueue.queues && clusterQueue.queues.length > 0 ? (
              clusterQueue.queues.map((queue) => {
                const reservations =
                  queue.reservation?.filter((flavor) => flavor.resources?.length) ?? [];
                const rowSpan = reservations.reduce(
                  (total, flavor) => total + flavor.resources.length,
                  0
                );
                const queueName = `${queue.namespace}/${queue.name}`;
                const queueLink = <Link to={`/local-queue/${queueName}`}>{queueName}</Link>;

                return (
                  <React.Fragment key={queueName}>
                    {rowSpan === 0 && (
                      <TableRow>
                        <TableCell>{queueLink}</TableCell>
                        <TableCell colSpan={4}>No reservation data</TableCell>
                      </TableRow>
                    )}
                    {reservations.map((reservation, resIndex) => (
                      <React.Fragment key={`${queue.name}-reservation-${resIndex}`}>
                        {reservation.resources.map((resource, resResourceIndex) => (
                          <TableRow key={`${queue.name}-${reservation.name}-${resource.name}`}>
                            {/* Display Queue Name with rowSpan across all flavors and resources */}
                            {resIndex === 0 && resResourceIndex === 0 && (
                              <TableCell rowSpan={rowSpan}>{queueLink}</TableCell>
                            )}

                            {/* Display Flavor Name with rowSpan across its resources */}
                            {resResourceIndex === 0 && (
                              <TableCell rowSpan={reservation.resources.length}>
                                <Link to={`/resource-flavor/${reservation.name}`}>
                                  {reservation.name}
                                </Link>
                              </TableCell>
                            )}

                            {/* Display Resource Name, Reservation, and Usage */}
                            <TableCell>{resource.name}</TableCell>
                            <TableCell>
                              {formatResourceValue(toNumber(resource.total), String(resource.name))}
                            </TableCell>
                            <TableCell>
                              {(() => {
                                const usageRes = queue.usage
                                  ?.find((u) => u.name === reservation.name)
                                  ?.resources?.find((res) => res.name === resource.name);
                                return usageRes
                                  ? formatResourceValue(
                                      toNumber(usageRes.total),
                                      String(resource.name)
                                    )
                                  : "N/A";
                              })()}
                            </TableCell>
                          </TableRow>
                        ))}
                      </React.Fragment>
                    ))}
                  </React.Fragment>
                );
              })
            ) : (
              // Render an empty row to maintain table structure
              <TableRow>
                <TableCell colSpan={5}>No local queues using this cluster queue</TableCell>
              </TableRow>
            )}
          </TableBody>
        </Table>
      </TableContainer>

      <Typography variant="h5" gutterBottom style={{ marginTop: "20px" }}>
        Admission Checks Strategy
      </Typography>
      {clusterQueue.spec?.admissionChecksStrategy?.admissionChecks?.length > 0 ? (
        <TableContainer component={Paper} className="tableContainerWithBorder">
          <Table size="small">
            <TableHead>
              <TableRow>
                <TableCell>Admission Check</TableCell>
                <TableCell>On Flavors</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {clusterQueue.spec.admissionChecksStrategy.admissionChecks.map((rule) => (
                <TableRow key={rule.name}>
                  <TableCell>
                    <Link to={`/admission-check/${rule.name}`}>{rule.name}</Link>
                  </TableCell>
                  <TableCell>
                    {rule.onFlavors?.length > 0 ? (
                      <Box display="flex" flexWrap="wrap" gap={0.5}>
                        {rule.onFlavors.map((flavor) => (
                          <Chip
                            key={flavor}
                            label={flavor}
                            size="small"
                            variant="outlined"
                            component={Link}
                            to={`/resource-flavor/${flavor}`}
                            clickable
                          />
                        ))}
                      </Box>
                    ) : (
                      "All flavors"
                    )}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </TableContainer>
      ) : (
        <Typography>No admission checks strategy configured.</Typography>
      )}
    </Paper>
  );
};

export default ClusterQueueDetail;
