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

import { Box, Chip, type ChipProps, Typography } from "@mui/material";
import type { Taint } from "../types";
import { formatTaint } from "../utils/taints";

const ChipList = ({ values, color }: { values: string[]; color?: ChipProps["color"] }) => {
  if (!values.length) {
    return (
      <Typography variant="body2" color="text.secondary">
        None
      </Typography>
    );
  }

  return (
    <Box sx={{ display: "flex", flexWrap: "wrap", gap: 0.5 }}>
      {values.map((value) => (
        <Chip
          key={value}
          label={value}
          title={value}
          size="small"
          variant="outlined"
          color={color}
        />
      ))}
    </Box>
  );
};

export const NodeLabelChips = ({ labels }: { labels?: Record<string, string> }) => (
  <ChipList
    values={Object.entries(labels ?? {})
      .map(([key, value]) => `${key}: ${value}`)
      .sort()}
  />
);

export const NodeTaintChips = ({ taints }: { taints?: Taint[] }) => (
  <ChipList values={(taints ?? []).map(formatTaint).sort()} color="warning" />
);
