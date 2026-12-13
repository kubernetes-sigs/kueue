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

// expandTopologyAssignment decodes Kueue's compressed TopologyAssignment slices
// into per-domain label values and pod counts for display.
export const expandTopologyAssignment = (topologyAssignment) => {
  const levels = topologyAssignment?.levels || [];
  const slices = topologyAssignment?.slices || [];
  if (levels.length === 0 || slices.length === 0) {
    return { levels, rows: [] };
  }

  const rows = [];
  for (const slice of slices) {
    const domainCount = slice?.domainCount ?? slice?.podCounts?.individual?.length ?? 0;
    for (let domainIdx = 0; domainIdx < domainCount; domainIdx += 1) {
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

  return { levels, rows };
};
