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
import { expandTopologyAssignment, expandTopologyAssignmentWindow } from './topologyAssignment';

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

describe('expandTopologyAssignmentWindow', () => {
  it('decodes only the requested window across slices without touching skipped slices', () => {
    const skippedSlice = {
      domainCount: 100000,
      get valuesPerLevel() {
        throw new Error('skipped slice should not be decoded');
      },
      podCounts: { universal: 1 },
    };

    const targetSlice = {
      domainCount: 3,
      valuesPerLevel: [
        { universal: 'block-2' },
        { individual: { prefix: 'node-', roots: ['x', 'y', 'z'] } },
      ],
      podCounts: { individual: [4, 5, 6] },
    };

    const result = expandTopologyAssignmentWindow(
      {
        levels: ['cloud.com/block', 'kubernetes.io/hostname'],
        slices: [skippedSlice, targetSlice, skippedSlice],
      },
      { offset: 100001, limit: 2 },
    );

    expect(result).toEqual({
      levels: ['cloud.com/block', 'kubernetes.io/hostname'],
      totalRows: 200003,
      rows: [
        { values: ['block-2', 'node-y'], count: 5 },
        { values: ['block-2', 'node-z'], count: 6 },
      ],
    });
  });

  it('decodes only the requested domain indices within a large slice', () => {
    const accessed = [];
    const roots = new Proxy([], {
      get(_target, prop) {
        if (typeof prop === 'string' && /^\d+$/.test(prop)) {
          accessed.push(Number(prop));
          return `h${prop}`;
        }
        return undefined;
      },
    });

    const result = expandTopologyAssignmentWindow(
      {
        levels: ['kubernetes.io/hostname'],
        slices: [
          {
            domainCount: 100000,
            valuesPerLevel: [{ individual: { prefix: 'node-', roots } }],
            podCounts: { universal: 1 },
          },
        ],
      },
      { offset: 500, limit: 3 },
    );

    expect(accessed).toEqual([500, 501, 502]);
    expect(result).toEqual({
      levels: ['kubernetes.io/hostname'],
      totalRows: 100000,
      rows: [
        { values: ['node-h500'], count: 1 },
        { values: ['node-h501'], count: 1 },
        { values: ['node-h502'], count: 1 },
      ],
    });
  });
});
