import { createRouter, createWebHistory } from 'vue-router';
import { getBasePath } from '@/utils/base-path.mjs';
/* Layout */
import Layout from '@/layout';
import {
  legacyRoutes,
  normalizePhysicalScopeRedirect,
} from './legacy-routes.mjs';

/**
 * constantRoutes
 * a base page that does not have permission requirements
 * all roles can be accessed
 */

export const constantRoutes = [
  {
    path: '/',
    component: Layout,
    redirect: '/overview',
    children: [
      {
        path: '/overview',
        component: () => import('@/views/overview/index.vue'),
        name: 'overview',
        meta: { title: 'routes.dashboard', icon: 'dashboard', noCache: true },
      },
      {
        path: '/nodes',
        component: () => import('@/views/nodes/index.vue'),
        name: 'nodes',
        meta: { title: 'routes.nodes', icon: 'vgpu-node', noCache: true },
      },
      {
        path: '/nodes/:uid',
        component: () => import('@/views/nodes/Detail.vue'),
        name: 'node-detail',
      },
      {
        path: '/accelerators',
        component: () => import('@/views/accelerators/index.vue'),
        name: 'accelerators',
        meta: { title: 'routes.cards', icon: 'vgpu-card', noCache: true },
      },
      {
        path: '/accelerators/:uuid',
        component: () => import('@/views/accelerators/Detail.vue'),
        name: 'accelerator-detail',
      },
      {
        path: '/workloads',
        component: () => import('@/views/workloads/index.vue'),
        name: 'workloads',
        meta: { title: 'routes.tasks', icon: 'vgpu-task', noCache: true },
      },
      {
        path: '/workloads/:uid',
        component: () => import('@/views/workloads/WorkloadDetail.vue'),
        name: 'workload-group-detail',
      },
      {
        path: '/workloads/:podUid/containers/:container',
        component: () => import('@/views/workloads/Detail.vue'),
        name: 'workload-detail',
      },
    ],
  },
  ...legacyRoutes,
  {
    path: '/:pathMatch(.*)*',
    name: 'not-found',
    component: () => import('@/views/error-page/404'),
    hidden: true,
  },
];

const router = createRouter({
  history: createWebHistory(getBasePath()),
  routes: constantRoutes,
});

// Older overview bookmarks used a separate physical-device list.
router.beforeEach(normalizePhysicalScopeRedirect);

export default router;
