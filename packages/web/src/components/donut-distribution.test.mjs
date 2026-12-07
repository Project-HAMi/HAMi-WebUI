import assert from 'node:assert/strict';
import test from 'node:test';
import { use } from 'echarts/core';
import { SVGRenderer } from 'echarts/renderers';
import { init } from '../plugins/echarts.mjs';
import { donutSliceColors } from '../metrics/vendor-colors.mjs';
import {
  buildDonutDistributionOption,
  formatDonutTooltip,
  formatKnownModelLabel,
  syncDonutHighlight,
} from './donut-distribution.mjs';

use([SVGRenderer]);

test('buildDonutDistributionOption removes seam border for single-slice rings and segments multi-slice rings', () => {
  const single = buildDonutDistributionOption([{ name: 'A100', value: 8 }]);
  assert.deepEqual(single.series[0].radius, ['66%', '88%']);
  assert.equal(single.series[0].minAngle, 3);
  assert.equal(single.series[0].itemStyle.borderWidth, 0);
  assert.equal(single.series[0].itemStyle.borderRadius, 0);

  const multi = buildDonutDistributionOption([
    { name: 'A100', value: 8 },
    { name: 'H100', value: 4 },
  ]);
  assert.equal(multi.series[0].itemStyle.borderWidth, 2);
  assert.equal(multi.series[0].itemStyle.borderRadius, 4);
  assert.equal(multi.series[0].itemStyle.borderColor, '#fff');
  assert.deepEqual(multi.series[0].emphasis, { scale: true, scaleSize: 4 });
});

test('formatDonutTooltip escapes untrusted text and renders optional detail', () => {
  const html = formatDonutTooltip({
    name: '<img src=x onerror=alert(1)>',
    color: '#5b8ff9" onclick="alert(1)',
    data: {
      tooltipTitle: 'A100 <80GB> & "SXM"',
      tooltipDetail: '4 (50%)',
    },
  });

  assert.doesNotMatch(html, /<img|<80GB>/);
  assert.match(html, /A100 &lt;80GB&gt; &amp; &quot;SXM&quot;/);
  assert.match(html, /4 \(50%\)/);
  assert.match(html, /background:#5b8ff9&quot; onclick=&quot;alert\(1\)/);
});

test('buildDonutDistributionOption renders vendor-colored slices cleanly in ECharts SSR without warnings', () => {
  const warnings = [];
  const origWarn = console.warn;
  const origError = console.error;
  console.warn = (...args) => warnings.push(args.join(' '));
  console.error = (...args) => warnings.push(args.join(' '));

  const rows = [
    { name: 'NVIDIA-A100-SXM4-80GB', vendor: 'NVIDIA', value: 8 },
    { name: 'Ascend910B3', vendor: 'Ascend', value: 4 },
    { name: 'DCU-K100_AI', vendor: 'DCU', value: 2 },
    { name: 'Unknown model', value: 2 },
  ];
  const colors = donutSliceColors(rows);

  let chart;
  try {
    chart = init(null, null, { renderer: 'svg', ssr: true, width: 164, height: 164 });
    chart.setOption(buildDonutDistributionOption(
      rows.map((row) => ({
        name: row.name,
        value: row.value,
        itemStyle: { color: colors.get(row.name) },
      })),
    ));
    const svg = chart.renderToSVGString();
    assert.match(svg, /^<svg\b/);
    assert.equal(chart.getModel().getSeriesByIndex(0).getData().count(), 4);
    syncDonutHighlight(chart, 'NVIDIA-A100-SXM4-80GB');
    syncDonutHighlight(chart, 'nonexistent-slice');
    syncDonutHighlight(chart, 1);
    syncDonutHighlight(chart, '');
  } finally {
    chart?.dispose();
    console.warn = origWarn;
    console.error = origError;
  }

  assert.deepEqual(warnings, []);
});

test('syncDonutHighlight always downplays before optional name or dataIndex highlight and skips disposed charts', () => {
  const actions = [];
  const fakeChart = {
    isDisposed: () => false,
    dispatchAction: (payload) => actions.push(payload),
  };

  syncDonutHighlight(fakeChart, 'lab-gpu-training');
  syncDonutHighlight(fakeChart, '');
  syncDonutHighlight(fakeChart, 2);
  syncDonutHighlight(fakeChart, -1);
  syncDonutHighlight({ isDisposed: () => true, dispatchAction: (payload) => actions.push(payload) }, 'ignored');
  syncDonutHighlight(null, 'ignored');

  assert.deepEqual(actions, [
    { type: 'downplay', seriesIndex: 0 },
    { type: 'highlight', seriesIndex: 0, name: 'lab-gpu-training' },
    { type: 'downplay', seriesIndex: 0 },
    { type: 'downplay', seriesIndex: 0 },
    { type: 'highlight', seriesIndex: 0, dataIndex: 2 },
    { type: 'downplay', seriesIndex: 0 },
  ]);
});

test('formatKnownModelLabel distinguishes 0 known models from singular and plural counts', () => {
  const formatCount = (count) => (count === 1 ? '1 model' : `${count} models`);
  assert.equal(formatKnownModelLabel(0, { formatCount, unknown: 'Unknown model' }), 'Unknown model');
  assert.equal(formatKnownModelLabel(1, { formatCount, unknown: 'Unknown model' }), '1 model');
  assert.equal(formatKnownModelLabel(7, { formatCount, unknown: 'Unknown model' }), '7 models');
});
