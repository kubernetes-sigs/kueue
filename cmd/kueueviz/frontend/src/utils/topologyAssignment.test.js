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

import { describe, it, expect } from 'vitest';
import { expandTopologyAssignment } from './topologyAssignment';

describe('expandTopologyAssignment', () => {
  it('handles missing or empty assignments', () => {
    expect(expandTopologyAssignment(undefined)).toEqual({ levels: [], rows: [] });
    expect(expandTopologyAssignment({ levels: [], slices: [] })).toEqual({ levels: [], rows: [] });
  });

  it('expands universal and individual values with prefix/suffix and pod counts', () => {
    const result = expandTopologyAssignment({
      levels: ['cloud.com/block', 'kubernetes.io/hostname'],
      slices: [
        {
          domainCount: 2,
          valuesPerLevel: [
            { universal: 'block-1' },
            { individual: { prefix: 'node-', roots: ['a', 'b'], suffix: '.zone' } },
          ],
          podCounts: { individual: [2, 3] },
        },
        {
          domainCount: 1,
          valuesPerLevel: [
            { universal: 'block-2' },
            { universal: 'node-c.zone' },
          ],
          podCounts: { universal: 4 },
        },
      ],
    });

    expect(result).toEqual({
      levels: ['cloud.com/block', 'kubernetes.io/hostname'],
      rows: [
        { values: ['block-1', 'node-a.zone'], count: 2 },
        { values: ['block-1', 'node-b.zone'], count: 3 },
        { values: ['block-2', 'node-c.zone'], count: 4 },
      ],
    });
  });
});
