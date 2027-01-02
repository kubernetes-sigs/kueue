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
import type { TopologyDetail as TopologyDetailData } from "../types";

const TopologyDetail = () => {
  const { topologyName } = useParams<{ topologyName: string }>();
  const { data: topology, error } = useWebSocket<TopologyDetailData>(
    `/ws/topology/${topologyName}`
  );

  if (error) return <ErrorMessage error={error} />;

  if (!topology || !topologyName || topology.name !== topologyName) {
    return (
      <Paper className="parentContainer">
        <Typography variant="h6">Loading...</Typography>
        <CircularProgress />
      </Paper>
    );
  }

  const levels = topology.spec?.levels || [];
  const flavors = [...(topology.flavors || [])].sort((a, b) =>
    (a.name || "").localeCompare(b.name || "")
  );
  const flavorsOmitted = (topology.omittedPanels || []).includes("flavors");

  return (
    <Paper className="parentContainer">
      <Box sx={{ display: "flex", alignItems: "center", justifyContent: "space-between", mb: 2 }}>
        <Typography variant="h4">Topology Detail: {topologyName}</Typography>
        <ViewYamlButton resourceType="topology" resourceName={topologyName} />
      </Box>

      <Box sx={{ mt: 3, width: "100%" }}>
        <Typography variant="h5" gutterBottom>
          Topology Levels
        </Typography>
        {levels.length === 0 ? (
          <Typography>No levels configured.</Typography>
        ) : (
          <TableContainer component={Paper} className="tableContainerWithBorder">
            <Table size="small">
              <TableHead>
                <TableRow>
                  <TableCell>Order</TableCell>
                  <TableCell>Node Label</TableCell>
                </TableRow>
              </TableHead>
              <TableBody>
                {levels.map((level, index) => (
                  <TableRow key={level.nodeLabel}>
                    <TableCell>{index + 1}</TableCell>
                    <TableCell>{level.nodeLabel}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </TableContainer>
        )}
      </Box>

      <Box sx={{ mt: 5, width: "100%" }}>
        <Typography variant="h5" gutterBottom>
          Resource Flavors Using This Topology{" "}
          {flavors.length > 0 && <Chip label={flavors.length} size="small" sx={{ ml: 1 }} />}
        </Typography>
        {flavorsOmitted ? (
          <Typography sx={{ color: "text.secondary" }}>
            Resource flavors list unavailable due to permissions.
          </Typography>
        ) : flavors.length === 0 ? (
          <Typography>No resource flavors are using this topology.</Typography>
        ) : (
          <TableContainer component={Paper} className="tableContainerWithBorder">
            <Table size="small">
              <TableHead>
                <TableRow>
                  <TableCell>Flavor Name</TableCell>
                  <TableCell>Node Labels</TableCell>
                </TableRow>
              </TableHead>
              <TableBody>
                {flavors.map((flavor) => (
                  <TableRow key={flavor.name}>
                    <TableCell>
                      <Link to={`/resource-flavor/${flavor.name}`}>{flavor.name}</Link>
                    </TableCell>
                    <TableCell>
                      {flavor.nodeLabels && Object.keys(flavor.nodeLabels).length > 0 ? (
                        <Box sx={{ display: "flex", flexWrap: "wrap", gap: 0.5 }}>
                          {Object.entries(flavor.nodeLabels).map(([key, value]) => (
                            <Chip
                              key={key}
                              label={`${key}: ${value}`}
                              size="small"
                              variant="outlined"
                            />
                          ))}
                        </Box>
                      ) : (
                        <Typography variant="body2" sx={{ color: "text.secondary" }}>
                          None
                        </Typography>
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

export default TopologyDetail;
