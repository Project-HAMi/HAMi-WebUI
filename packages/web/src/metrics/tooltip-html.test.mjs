import assert from 'node:assert/strict';
import test from 'node:test';

import {
  buildTimeSeriesTooltipFormatter,
  escapeTooltipHtmlText,
} from './tooltip-html.mjs';

test('tooltip text escapes every HTML-significant character', () => {
  assert.equal(
    escapeTooltipHtmlText(`A&B <C> "D" 'E'`),
    'A&amp;B &lt;C&gt; &quot;D&quot; &#39;E&#39;',
  );
});

test('every series tooltip escapes the names a cluster supplies', () => {
  const formatter = buildTimeSeriesTooltipFormatter({ digits: 1, unit: '%' });
  const tooltip = formatter([
    {
      axisValueLabel: '12:00<script>',
      seriesName: 'node-a"<img src=x onerror="globalThis.compromised=true">',
      color: '#5B8FF9',
      value: 42.125,
    },
  ]);

  assert.doesNotMatch(tooltip, /<\s*(?:img|script)\b/i);
  assert.match(tooltip, /12:00&lt;script&gt;/);
  assert.match(tooltip, /node-a&quot;&lt;img/);
  assert.match(tooltip, /42\.1 %/);
  assert.equal(formatter([]), '');
});
