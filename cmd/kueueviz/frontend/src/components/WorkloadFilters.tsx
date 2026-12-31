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
import {
  emptyFilters,
  type WorkloadFilterOptions,
  type WorkloadFilterValues,
} from "../utils/workloadFilters";

type FilterSelectProps = {
  label: string;
  value: string;
  choices: string[];
  onChange: (value: string) => void;
  all?: string;
  error?: string | null;
};

const FilterSelect = ({
  label,
  value,
  choices,
  onChange,
  all = "All",
  error,
}: FilterSelectProps) => (
  <TextField
    select
    label={label}
    size="small"
    value={value}
    onChange={(e) => onChange(e.target.value)}
    sx={{ minWidth: 155 }}
    error={!!error}
    helperText={error}
    slotProps={{
      inputLabel: { shrink: true },
      select: { displayEmpty: true },
      formHelperText: { role: "alert" },
    }}
  >
    <MenuItem value="">{all}</MenuItem>
    {[...new Set([...choices, value].filter(Boolean))].sort().map((choice) => (
      <MenuItem key={choice} value={choice}>
        {choice}
      </MenuItem>
    ))}
  </TextField>
);

type WorkloadFiltersProps = {
  filters: WorkloadFilterValues;
  onChange: (next: WorkloadFilterValues) => void;
  namespaces: string[];
  options?: WorkloadFilterOptions;
  namespaceError?: string | null;
};

const WorkloadFilters = ({
  filters,
  onChange,
  namespaces,
  options,
  namespaceError,
}: WorkloadFiltersProps) => {
  const [draft, setDraft] = useState(filters.search);
  return (
    <Box
      component="form"
      aria-label="Workload filters"
      onSubmit={(event) => {
        event.preventDefault();
        onChange({ ...filters, search: draft.trim() });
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
      <FilterSelect
        label="Filter by namespace"
        all="All namespaces"
        choices={namespaces}
        value={filters.namespace}
        onChange={(namespace) => onChange({ ...filters, namespace })}
        error={namespaceError}
      />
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
          <Button type="submit" variant="outlined" sx={{ height: 40 }}>
            Search
          </Button>
          <FilterSelect
            label="Status"
            choices={["Pending", "QuotaReserved", "Admitted", "Finished"]}
            value={filters.status}
            onChange={(status) => onChange({ ...filters, status })}
          />
          <FilterSelect
            label="Local queue"
            choices={options.localQueues}
            value={filters.localQueue}
            onChange={(localQueue) => onChange({ ...filters, localQueue })}
          />
          <FilterSelect
            label="Admitted cluster queue"
            choices={options.clusterQueues}
            value={filters.clusterQueue}
            onChange={(clusterQueue) => onChange({ ...filters, clusterQueue })}
          />
          <FormControlLabel
            sx={{ height: 40 }}
            control={
              <Checkbox
                checked={filters.preempted}
                onChange={(e) => onChange({ ...filters, preempted: e.target.checked })}
              />
            }
            label="Preempted only"
          />
        </>
      )}
      <Button
        sx={{ height: 40 }}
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
};

export default WorkloadFilters;
