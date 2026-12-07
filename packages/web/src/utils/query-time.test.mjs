import assert from 'node:assert/strict';
import test from 'node:test';

import dayjs from 'dayjs';
import { effectScope, nextTick, ref } from 'vue';

import useTrendTimeRange from '../components/useTrendTimeRange.js';
import { useTelemetryTrends } from '../hooks/useTelemetryTrends.mjs';
import { buildTimeSeriesOptions } from '../metrics/chart-presets.mjs';
import { timeParse } from './index.js';
import { formatQueryTimestamp } from './query-time.mjs';

test('query timestamps identify the same instant across explicit time zones', () => {
  for (const value of [
    '2026-10-07T04:00:00.999Z',
    '2026-10-07T12:00:00.999+08:00',
    '2026-10-07T00:00:00.999-04:00',
  ]) {
    assert.equal(formatQueryTimestamp(new Date(value)), '2026-10-07T04:00:00Z');
  }
});

test('query timestamps truncate milliseconds without rounding or mutating the input', () => {
  const value = new Date('2026-10-07T23:59:59.999Z');
  assert.equal(formatQueryTimestamp(value), '2026-10-07T23:59:59Z');
  assert.equal(value.toISOString(), '2026-10-07T23:59:59.999Z');
  assert.equal(formatQueryTimestamp(new Date('2026-10-08T00:00:00.001Z')), '2026-10-08T00:00:00Z');
});

test('explicit offsets preserve distinct instants in the repeated DST hour', () => {
  assert.equal(formatQueryTimestamp(new Date('2026-11-01T01:30:00-04:00')), '2026-11-01T05:30:00Z');
  assert.equal(formatQueryTimestamp(new Date('2026-11-01T01:30:00-05:00')), '2026-11-01T06:30:00Z');
});

test('preset refreshes and local picker ranges reach telemetry as UTC seconds', async (t) => {
  const originalTZ = process.env.TZ;
  t.after(() => {
    if (originalTZ === undefined) delete process.env.TZ;
    else process.env.TZ = originalTZ;
  });
  const octoberUTC = ['2026-10-06T10:12:34Z', '2026-10-06T11:23:45Z'];
  for (const [zone, localStart, localEnd, expectedUTC] of [
    ['UTC', '2026-10-06 10:12:34', '2026-10-06 11:23:45', octoberUTC],
    ['Asia/Shanghai', '2026-10-06 18:12:34', '2026-10-06 19:23:45', octoberUTC],
    ['America/New_York', '2026-10-06 06:12:34', '2026-10-06 07:23:45', octoberUTC],
    ['America/New_York', '2026-01-06 05:12:34', '2026-01-06 06:23:45', ['2026-01-06T10:12:34Z', '2026-01-06T11:23:45Z']],
    ['America/New_York', '2026-03-08 01:30:00', '2026-03-08 03:30:00', ['2026-03-08T06:30:00Z', '2026-03-08T07:30:00Z']],
  ]) {
    process.env.TZ = zone;
    const scope = effectScope();
    t.after(() => scope.stop());
    let now = Date.parse('2026-10-07T12:00:00.987Z');
    const times = ref([]);
    const requests = [];
    const picker = scope.run(() => {
      const range = useTrendTimeRange(times, (dates) => { times.value = dates; }, () => now);
      useTelemetryTrends({
        times,
        scope: 'cluster',
        metrics: [{ metric: 'compute_utilization_percent' }],
        client: {
          async getTelemetryTrends({ start, end }) {
            requests.push([start, end]);
            return { series: [] };
          },
        },
      });
      return range;
    });
    now = Date.parse('2026-10-07T12:01:01.999Z');
    picker.refreshRange();
    await nextTick();
    picker.selectRange('custom');
    picker.applyCustomRange([dayjs(localStart).toDate(), dayjs(localEnd).toDate()]);
    await nextTick();
    picker.refreshRange();
    await nextTick();

    assert.deepEqual(requests, [
      ['2026-10-07T11:00:00Z', '2026-10-07T12:00:00Z'],
      ['2026-10-07T11:01:01Z', '2026-10-07T12:01:01Z'],
      expectedUTC,
      expectedUTC,
    ], `${zone} starting at ${localStart}`);
  }
});

test('UTC query serialization leaves input, axis, and tooltip formatting in local time', () => {
  const originalTZ = process.env.TZ;
  const value = new Date('2026-10-07T12:00:00.987Z');
  try {
    for (const [timezone, localTime] of [
      ['UTC', '12:00'],
      ['Asia/Shanghai', '20:00'],
      ['America/New_York', '08:00'],
    ]) {
      process.env.TZ = timezone;
      const label = `2026-10-07 ${localTime}:00`;
      const options = buildTimeSeriesOptions({
        series: [{ name: 'Usage', data: [{ timestamp: value.getTime(), value: 42 }] }],
      });
      assert.equal(formatQueryTimestamp(value), '2026-10-07T12:00:00Z');
      assert.equal(timeParse(value), label);
      assert.deepEqual(options.series[0].data.map((point) => point.value ?? point), [[value.getTime(), 42]]);
      assert.ok(options.tooltip.formatter([{ axisValue: String(value.getTime()), seriesName: 'Usage', value: 42 }]).includes(label));
    }
  } finally {
    if (originalTZ === undefined) delete process.env.TZ;
    else process.env.TZ = originalTZ;
  }
});
