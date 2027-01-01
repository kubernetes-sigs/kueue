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

import { Link } from "react-router-dom";
import {
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
  Typography,
} from "@mui/material";
import type { Workload } from "../types";

const WorkloadQuota = ({ workload }: { workload: Workload }) => {
  const admission = workload.status?.admission;
  const requestedCounts = new Map(workload.spec?.podSets?.map(({ name, count }) => [name, count]));

  return (
    <>
      <Typography variant="h5" gutterBottom sx={{ mt: 2 }}>
        Quota at admission
      </Typography>
      {admission?.clusterQueue && (
        <Typography>
          <strong>Reserving ClusterQueue:</strong>{" "}
          <Link to={`/cluster-queue/${admission.clusterQueue}`}>{admission.clusterQueue}</Link>
        </Typography>
      )}
      {admission?.podSetAssignments?.length ? (
        <TableContainer>
          <Table size="small" aria-label="Quota at admission by pod set">
            <TableHead>
              <TableRow>
                <TableCell>Pod set</TableCell>
                <TableCell align="right">Requested pods</TableCell>
                <TableCell align="right">Pods at admission</TableCell>
                <TableCell>Quota reserved (pod set total)</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {admission.podSetAssignments.map(({ name, count, resourceUsage, flavors }) => {
                const requested = requestedCounts.get(name);
                const quantities = Object.entries(resourceUsage ?? {});
                return (
                  <TableRow key={name}>
                    <TableCell component="th" scope="row">
                      {name}
                    </TableCell>
                    <TableCell align="right">{requested ?? "N/A"}</TableCell>
                    <TableCell align="right">{count ?? requested ?? "N/A"}</TableCell>
                    <TableCell>
                      {quantities.length
                        ? quantities.map(([resource, quantity]) => (
                            <div key={resource}>
                              {resource}: {quantity}
                              {flavors?.[resource] && (
                                <>
                                  {" "}
                                  ·{" "}
                                  <Link to={`/resource-flavor/${flavors[resource]}`}>
                                    {flavors[resource]}
                                  </Link>
                                </>
                              )}
                            </div>
                          ))
                        : "Not reported"}
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        </TableContainer>
      ) : (
        <Typography color="text.secondary">
          {admission ? "No pod set assignments reported." : "No quota reservation is recorded."}
        </Typography>
      )}
    </>
  );
};

export default WorkloadQuota;
