import assert from 'node:assert/strict';
import test from 'node:test';
import { nextAllocationSort, sortByAllocationValue } from './allocation-sort.mjs';

test('nextAllocationSort cycles default -> desc -> asc -> default and resets on field switch', () => {
  const s1 = nextAllocationSort({ field: '', direction: '' }, 'compute');
  assert.deepEqual(s1, { field: 'compute', direction: 'desc' });

  const s2 = nextAllocationSort(s1, 'compute');
  assert.deepEqual(s2, { field: 'compute', direction: 'asc' });

  const s3 = nextAllocationSort(s2, 'compute');
  assert.deepEqual(s3, { field: '', direction: '' });

  const switched = nextAllocationSort(s1, 'memory');
  assert.deepEqual(switched, { field: 'memory', direction: 'desc' });
});

test('sortByAllocationValue pins missing rows to the bottom and preserves tie order', () => {
  const rows = [
    { id: 'a', compute: undefined },
    { id: 'b', compute: 50 },
    { id: 'c', compute: 0 },
    { id: 'd', compute: 50 },
    { id: 'e', compute: 100 },
    { id: 'f', compute: -1 },
  ];
  const getter = (row, field) => row[field];

  assert.deepEqual(
    sortByAllocationValue(rows, { field: '', direction: '' }, getter).map((r) => r.id),
    ['a', 'b', 'c', 'd', 'e', 'f'],
  );
  assert.deepEqual(
    sortByAllocationValue(rows, { field: 'compute', direction: 'desc' }, getter).map((r) => r.id),
    ['e', 'b', 'd', 'c', 'a', 'f'],
  );
  assert.deepEqual(
    sortByAllocationValue(rows, { field: 'compute', direction: 'asc' }, getter).map((r) => r.id),
    ['c', 'b', 'd', 'e', 'a', 'f'],
  );
  // Original array must never be mutated.
  assert.deepEqual(rows.map((r) => r.id), ['a', 'b', 'c', 'd', 'e', 'f']);
});
