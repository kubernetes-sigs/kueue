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

import { useMemo } from "react";
import { Link } from "react-router-dom";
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
import type { AdmissionCheck, ConditionStatus } from "../types";

const activeConditionStatus = (check: AdmissionCheck): ConditionStatus => {
  const cond = (check.status?.conditions || []).find((c) => c.type === "Active");
  return cond ? cond.status : "Unknown";
};

const AdmissionChecks = () => {
  const { data: checksData, error } = useWebSocket<AdmissionCheck[]>("/ws/admission-checks");
  const checks = useMemo(() => {
    if (!checksData || !Array.isArray(checksData)) return [];
    return [...checksData].sort((a, b) => (a.name || "").localeCompare(b.name || ""));
  }, [checksData]);

  if (error) return <ErrorMessage error={error} />;

  return (
    <Paper className="parentContainer">
      <Typography variant="h4" gutterBottom>
        Admission Checks
      </Typography>
      {checksData === null ? (
        <Box sx={{ display: "flex", justifyContent: "center", my: 4 }}>
          <CircularProgress />
        </Box>
      ) : checks.length === 0 ? (
        <Typography>No Admission Checks found.</Typography>
      ) : (
        <TableContainer component={Paper} className="tableContainerWithBorder">
          <Table>
            <TableHead>
              <TableRow>
                <TableCell>Name</TableCell>
                <TableCell>Controller Name</TableCell>
                <TableCell>Parameters</TableCell>
                <TableCell>Active</TableCell>
                <TableCell align="right">Actions</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {checks.map((check) => {
                const params = check.spec?.parameters;
                const activeStatus = activeConditionStatus(check);
                return (
                  <TableRow key={check.name}>
                    <TableCell>
                      <Link to={`/admission-check/${check.name}`}>{check.name}</Link>
                    </TableCell>
                    <TableCell>{check.spec?.controllerName || "-"}</TableCell>
                    <TableCell>
                      {params ? `${params.kind} (${params.apiGroup}): ${params.name}` : "-"}
                    </TableCell>
                    <TableCell>
                      <Chip
                        label={activeStatus}
                        size="small"
                        color={
                          activeStatus === "True"
                            ? "success"
                            : activeStatus === "False"
                              ? "error"
                              : "default"
                        }
                        variant="outlined"
                      />
                    </TableCell>
                    <TableCell align="right">
                      <Box sx={{ display: "flex", justifyContent: "flex-end" }}>
                        <ViewYamlButton resourceType="admissioncheck" resourceName={check.name} />
                      </Box>
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        </TableContainer>
      )}
    </Paper>
  );
};

export default AdmissionChecks;
