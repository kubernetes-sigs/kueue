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

import { Box, Button, Checkbox, FormControlLabel, MenuItem, TextField } from "@mui/material";
import { useState } from "react";
import { emptyFilters } from "../utils/workloadFilters";

export default function WorkloadFilters({
  filters,
  onChange,
  namespaces,
  options,
  namespaceError,
}) {
  const [draft, setDraft] = useState(filters.search);
  const change = (field, value) => onChange({ ...filters, [field]: value });
  const select = (key, label, choices, all = "All") => (
    <TextField
      select
      label={label}
      size="small"
      value={filters[key]}
      onChange={(e) => change(key, e.target.value)}
      sx={{ minWidth: 155 }}
      error={key === "namespace" && !!namespaceError}
      helperText={key === "namespace" ? namespaceError : undefined}
      slotProps={{
        inputLabel: { shrink: true },
        select: { displayEmpty: true },
        formHelperText: { role: "alert" },
      }}
    >
      <MenuItem value="">{all}</MenuItem>
      {[...new Set([...choices, filters[key]].filter(Boolean))].sort().map((value) => (
        <MenuItem key={value} value={value}>
          {value}
        </MenuItem>
      ))}
    </TextField>
  );
  return (
    <Box
      component="form"
      aria-label="Workload filters"
      onSubmit={(event) => {
        event.preventDefault();
        change("search", draft.trim());
      }}
      sx={{
        display: "flex",
        flexWrap: "wrap",
        alignItems: "flex-start",
        gap: 1.5,
        width: "95%",
        my: 1,
      }}
    >
      {select("namespace", "Filter by namespace", namespaces, "All namespaces")}
      {options && (
        <>
          <TextField
            type="search"
            size="small"
            label="Workload or owner"
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
            placeholder="Name or kind/name"
          />
          <Button type="submit" variant="outlined">
            Search
          </Button>
          {select("status", "Status", ["Pending", "QuotaReserved", "Admitted", "Finished"])}
          {select("localQueue", "Local queue", options.localQueues)}
          {select("clusterQueue", "Admitted cluster queue", options.clusterQueues)}
          <FormControlLabel
            control={
              <Checkbox
                checked={filters.preempted}
                onChange={(e) => change("preempted", e.target.checked)}
              />
            }
            label="Preempted only"
          />
        </>
      )}
      <Button
        disabled={!Object.values(filters).some(Boolean) && !draft}
        onClick={() => {
          setDraft("");
          onChange(emptyFilters);
        }}
      >
        Clear filters
      </Button>
    </Box>
  );
}
