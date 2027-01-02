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

import { useParams, Link } from "react-router-dom";
import {
  Typography,
  Paper,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
  CircularProgress,
  Box,
  Chip,
} from "@mui/material";
import useWebSocket from "../hooks/useWebSocket";
import "../App.css";
import ErrorMessage from "../components/ErrorMessage";
import ViewYamlButton from "../components/ViewYamlButton";
import type { AdmissionCheckDetail as AdmissionCheckDetailData } from "../types";

const AdmissionCheckDetail = () => {
  const { admissionCheckName } = useParams<{ admissionCheckName: string }>();
  const { data: check, error } = useWebSocket<AdmissionCheckDetailData>(
    `/ws/admission-check/${admissionCheckName}`
  );

  if (error) return <ErrorMessage error={error} />;

  if (!check || !admissionCheckName || check.name !== admissionCheckName) {
    return (
      <Paper className="parentContainer">
        <Typography variant="h6">Loading...</Typography>
        <CircularProgress />
      </Paper>
    );
  }

  const params = check.spec?.parameters;
  const conditions = check.status?.conditions || [];
  const clusterQueues = [...(check.clusterQueues || [])].sort((a, b) =>
    (a.name || "").localeCompare(b.name || "")
  );
  const clusterQueuesOmitted = (check.omittedPanels || []).includes("clusterQueues");

  return (
    <Paper className="parentContainer">
      <Box sx={{ display: "flex", alignItems: "center", justifyContent: "space-between", mb: 2 }}>
        <Typography variant="h4">Admission Check Detail: {admissionCheckName}</Typography>
        <ViewYamlButton resourceType="admissioncheck" resourceName={admissionCheckName} />
      </Box>

      <Box sx={{ mt: 2, display: "flex", flexDirection: "column", gap: 1 }}>
        <Typography variant="body1">
          <strong>Controller Name:</strong> {check.spec?.controllerName || "-"}
        </Typography>
        <Typography variant="body1">
          <strong>Parameters:</strong>{" "}
          {params ? `${params.kind} (${params.apiGroup}): ${params.name}` : "None"}
        </Typography>
      </Box>

      <Box sx={{ mt: 4, width: "100%" }}>
        <Typography variant="h5" gutterBottom>
          Conditions
        </Typography>
        {conditions.length === 0 ? (
          <Typography>No conditions reported.</Typography>
        ) : (
          <TableContainer component={Paper} className="tableContainerWithBorder">
            <Table size="small">
              <TableHead>
                <TableRow>
                  <TableCell>Type</TableCell>
                  <TableCell>Status</TableCell>
                  <TableCell>Reason</TableCell>
                  <TableCell>Message</TableCell>
                </TableRow>
              </TableHead>
              <TableBody>
                {conditions.map((cond) => (
                  <TableRow key={cond.type}>
                    <TableCell>{cond.type}</TableCell>
                    <TableCell>{cond.status}</TableCell>
                    <TableCell>{cond.reason || "-"}</TableCell>
                    <TableCell>{cond.message || "-"}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </TableContainer>
        )}
      </Box>

      <Box sx={{ mt: 4, width: "100%" }}>
        <Typography variant="h5" gutterBottom>
          Cluster Queues Using This Admission Check{" "}
          {clusterQueues.length > 0 && (
            <Chip label={clusterQueues.length} size="small" sx={{ ml: 1 }} />
          )}
        </Typography>
        {clusterQueuesOmitted ? (
          <Typography sx={{ color: "text.secondary" }}>
            Cluster queues list unavailable due to permissions.
          </Typography>
        ) : clusterQueues.length === 0 ? (
          <Typography>No cluster queues are using this admission check.</Typography>
        ) : (
          <TableContainer component={Paper} className="tableContainerWithBorder">
            <Table size="small">
              <TableHead>
                <TableRow>
                  <TableCell>Cluster Queue</TableCell>
                  <TableCell>On Flavors</TableCell>
                </TableRow>
              </TableHead>
              <TableBody>
                {clusterQueues.map((cq) => (
                  <TableRow key={cq.name}>
                    <TableCell>
                      <Link to={`/cluster-queue/${cq.name}`}>{cq.name}</Link>
                    </TableCell>
                    <TableCell>
                      {cq.onFlavors && cq.onFlavors.length > 0 ? (
                        <Box sx={{ display: "flex", flexWrap: "wrap", gap: 0.5 }}>
                          {cq.onFlavors.map((flavor) => (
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
        )}
      </Box>
    </Paper>
  );
};

export default AdmissionCheckDetail;
