import { nextTick, onBeforeUnmount, onMounted, ref } from 'vue';

function distributeOffsets(items, sortFn, maxHalfSpan) {
  const count = items.length;
  if (count <= 1) return new Map(items.map((item) => [item.edge.key, 0]));
  const ordered = [...items].sort(sortFn);
  const halfSpan = Math.min(maxHalfSpan, (count - 1) * 4);
  const step = (halfSpan * 2) / (count - 1);
  const offsets = new Map();
  ordered.forEach((item, index) => {
    offsets.set(item.edge.key, -halfSpan + index * step);
  });
  return offsets;
}

export default function useTopologyEdges({ containerRef, edges }) {
  const paths = ref([]);
  const nodeElements = new Map();
  let observer;
  let rafId;

  const setNodeRef = (id) => (el) => {
    if (el) nodeElements.set(id, el.$el || el);
    else nodeElements.delete(id);
  };

  const compute = () => {
    const container = containerRef.value;
    if (!container) {
      paths.value = [];
      return;
    }
    const base = container.getBoundingClientRect();
    const scrollX = container.scrollLeft || 0;
    const scrollY = container.scrollTop || 0;
    const rawItems = [];
    const bySource = new Map();
    const byTarget = new Map();

    const anchorCenterY = (el, rect) => {
      const head = el.classList?.contains('topology-group') ? el.querySelector('.topology-group__head') : null;
      const refRect = head ? head.getBoundingClientRect() : rect;
      return refRect.top + refRect.height / 2 - base.top + scrollY;
    };

    for (const edge of edges.value || []) {
      const fromEl = nodeElements.get(edge.from);
      const toEl = nodeElements.get(edge.to);
      if (!fromEl || !toEl) continue;
      const fromRect = fromEl.getBoundingClientRect();
      const toRect = toEl.getBoundingClientRect();
      if (!fromRect.width || !toRect.width) continue;

      const x1 = fromRect.right - base.left + scrollX;
      const fromCenterY = anchorCenterY(fromEl, fromRect);
      const x2 = toRect.left - base.left + scrollX;
      const toCenterY = anchorCenterY(toEl, toRect);

      // Keep Pod-to-GPU edges level while exiting their enclosing group card's right padding.
      const parentGroup = fromEl.classList?.contains('topology-pod') ? fromEl.closest('.topology-group') : null;
      const exitX = parentGroup
        ? Math.max(x1, parentGroup.getBoundingClientRect().right - base.left + scrollX)
        : x1;

      const item = { edge, x1, exitX, fromCenterY, x2, toCenterY };
      rawItems.push(item);

      if (!bySource.has(edge.from)) bySource.set(edge.from, []);
      bySource.get(edge.from).push(item);

      if (!byTarget.has(edge.to)) byTarget.set(edge.to, []);
      byTarget.get(edge.to).push(item);
    }

    const sourceOffsets = new Map();
    for (const group of bySource.values()) {
      const map = distributeOffsets(group, (a, b) => a.toCenterY - b.toCenterY, 10);
      for (const [key, offset] of map.entries()) sourceOffsets.set(key, offset);
    }

    const targetOffsets = new Map();
    for (const group of byTarget.values()) {
      const map = distributeOffsets(group, (a, b) => a.fromCenterY - b.fromCenterY, 12);
      for (const [key, offset] of map.entries()) targetOffsets.set(key, offset);
    }

    paths.value = rawItems.map(({ edge, x1, exitX, fromCenterY, x2, toCenterY }) => {
      const y1 = Math.round((fromCenterY + (sourceOffsets.get(edge.key) || 0)) * 10) / 10;
      const y2 = Math.round((toCenterY + (targetOffsets.get(edge.key) || 0)) * 10) / 10;
      const sx = Math.round(x1 * 10) / 10;
      const ex = Math.round(exitX * 10) / 10;
      const tx = Math.round(x2 * 10) / 10;
      const dx = Math.max(16, Math.min(56, (tx - ex) * 0.45));
      const lead = ex > sx + 0.5 ? `L ${ex} ${y1} ` : '';
      return {
        ...edge,
        x1: sx,
        y1,
        x2: tx,
        y2,
        d: `M ${sx} ${y1} ${lead}C ${ex + dx} ${y1}, ${tx - dx} ${y2}, ${tx} ${y2}`,
      };
    });
  };

  const scheduleCompute = async () => {
    await nextTick();
    if (rafId) cancelAnimationFrame(rafId);
    rafId = requestAnimationFrame(compute);
  };

  onMounted(() => {
    if (typeof ResizeObserver === 'function' && containerRef.value) {
      observer = new ResizeObserver(scheduleCompute);
      observer.observe(containerRef.value);
    }
    scheduleCompute();
  });

  onBeforeUnmount(() => {
    observer?.disconnect();
    if (rafId) cancelAnimationFrame(rafId);
  });

  return {
    paths,
    setNodeRef,
    scheduleCompute,
  };
}
