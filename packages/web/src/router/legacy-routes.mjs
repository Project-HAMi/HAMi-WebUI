const firstValue = (value) => (Array.isArray(value) ? value[0] : value);

export const legacyWorkloadDetail = (to) => {
  const { name, podUid, ...query } = to.query;
  const container = firstValue(name);
  const uid = firstValue(podUid);
  return container && uid
    ? { name: 'workload-detail', params: { podUid: uid, container }, query }
    : { name: 'workloads', query };
};

// Earlier paths, kept so existing bookmarks and embeds still resolve.
export const legacyRoutes = [
  { path: '/admin/vgpu', redirect: '/nodes' },
  { path: '/admin/vgpu/monitor', redirect: '/overview' },
  { path: '/admin/vgpu/monitor/overview', redirect: '/overview' },
  { path: '/admin/vgpu/node/admin', redirect: '/nodes' },
  {
    path: '/admin/vgpu/node/admin/:uid',
    redirect: (to) => ({ name: 'node-detail', params: { uid: to.params.uid } }),
  },
  { path: '/admin/vgpu/card/admin', redirect: '/accelerators' },
  {
    path: '/admin/vgpu/card/admin/:uuid',
    redirect: (to) => ({ name: 'accelerator-detail', params: { uuid: to.params.uuid } }),
  },
  { path: '/admin/vgpu/task/admin', redirect: '/workloads' },
  { path: '/admin/vgpu/task/admin/detail', redirect: legacyWorkloadDetail },
];

// Older overview bookmarks used a separate physical-device list.
export const normalizePhysicalScopeRedirect = (to) => {
  if (to.name === 'accelerators' && to.query.scope === 'physical') {
    return { path: to.path, query: { ...to.query, scope: undefined }, hash: to.hash, replace: true };
  }
  return undefined;
};
