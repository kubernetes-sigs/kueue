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

const sliceDomainCount = (slice) =>
  Math.max(0, Number(slice?.domainCount ?? slice?.podCounts?.individual?.length ?? 0) || 0);

// expandTopologyAssignmentWindow decodes only the [offset, offset + limit)
// window of Kueue's compressed TopologyAssignment slices, skipping out-of-range
// slices without allocating rows for them.
export const expandTopologyAssignmentWindow = (
  topologyAssignment,
  { offset = 0, limit = Infinity } = {},
) => {
  const levels = topologyAssignment?.levels || [];
  const slices = topologyAssignment?.slices || [];
  if (levels.length === 0 || slices.length === 0) {
    return { levels, rows: [], totalRows: 0 };
  }

  const start = Math.max(0, offset);
  const end = limit === Infinity ? Infinity : start + Math.max(0, limit);
  const rows = [];
  let totalRows = 0;

  for (const slice of slices) {
    const domainCount = sliceDomainCount(slice);
    const sliceStart = totalRows;
    const sliceEnd = sliceStart + domainCount;
    totalRows = sliceEnd;

    if (sliceEnd <= start || sliceStart >= end) {
      continue;
    }

    const fromIdx = Math.max(0, start - sliceStart);
    const toIdx = Math.min(domainCount, end - sliceStart);

    for (let domainIdx = fromIdx; domainIdx < toIdx; domainIdx += 1) {
      const values = levels.map((_, levelIdx) => {
        const levelVal = slice?.valuesPerLevel?.[levelIdx];
        if (levelVal?.universal !== undefined) {
          return levelVal.universal;
        }
        const individual = levelVal?.individual;
        if (!individual) {
          return '';
        }
        return `${individual.prefix ?? ''}${individual.roots?.[domainIdx] ?? ''}${individual.suffix ?? ''}`;
      });
      const count = slice?.podCounts?.universal ?? slice?.podCounts?.individual?.[domainIdx] ?? 0;
      rows.push({ values, count });
    }
  }

  return { levels, rows, totalRows };
};

// expandTopologyAssignment decodes Kueue's compressed TopologyAssignment slices
// into per-domain label values and pod counts for display.
export const expandTopologyAssignment = (topologyAssignment) => {
  const { levels, rows } = expandTopologyAssignmentWindow(topologyAssignment);
  return { levels, rows };
};
