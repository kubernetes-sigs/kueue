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
} from "@mui/material";
import useWebSocket from "../hooks/useWebSocket";
import "../App.css";
import ErrorMessage from "../components/ErrorMessage";
import ViewYamlButton from "../components/ViewYamlButton";
import type { Topology } from "../types";

const Topologies = () => {
  const { data: topologiesData, error } = useWebSocket<Topology[]>("/ws/topologies");
  const topologies = useMemo(() => {
    if (!topologiesData || !Array.isArray(topologiesData)) return [];
    return [...topologiesData].sort((a, b) => (a.name || "").localeCompare(b.name || ""));
  }, [topologiesData]);

  if (error) return <ErrorMessage error={error} />;

  return (
    <Paper className="parentContainer">
      <Typography variant="h4" gutterBottom>
        Topologies
      </Typography>
      {topologiesData === null ? (
        <Box sx={{ display: "flex", justifyContent: "center", my: 4 }}>
          <CircularProgress />
        </Box>
      ) : topologies.length === 0 ? (
        <Typography>No Topologies found.</Typography>
      ) : (
        <TableContainer component={Paper} className="tableContainerWithBorder">
          <Table>
            <TableHead>
              <TableRow>
                <TableCell>Name</TableCell>
                <TableCell>Levels</TableCell>
                <TableCell align="right">Actions</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {topologies.map((topology) => (
                <TableRow key={topology.name}>
                  <TableCell>
                    <Link to={`/topology/${topology.name}`}>{topology.name}</Link>
                  </TableCell>
                  <TableCell>
                    {topology.spec?.levels?.length
                      ? topology.spec.levels.map((level) => level.nodeLabel).join(" → ")
                      : "None"}
                  </TableCell>
                  <TableCell align="right">
                    <Box sx={{ display: "flex", justifyContent: "flex-end" }}>
                      <ViewYamlButton resourceType="topology" resourceName={topology.name} />
                    </Box>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </TableContainer>
      )}
    </Paper>
  );
};

export default Topologies;
