import { getBasePath } from '../utils/base-path.mjs';

const DEFAULT_REQUEST_TIMEOUT = 60000;
const defaultRequestTimeout = (() => {
  const raw = typeof import.meta !== 'undefined' && import.meta.env
    ? import.meta.env.VITE_APP_REQUEST_TIMEOUT
    : undefined;
  const parsed = Number.parseInt(raw, 10);
  return Number.isFinite(parsed) && parsed > 0 ? parsed : DEFAULT_REQUEST_TIMEOUT;
})();

export class ApiClientError extends Error {
  constructor({ status, code, reason = '', message = '', metadata = {}, url = '' }) {
    super(message || reason || `HTTP ${status}`);
    this.name = 'ApiClientError';
    this.status = status;
    this.code = code;
    this.reason = reason;
    this.metadata = metadata;
    this.url = url;
  }
}

function requireNonEmpty(name, value) {
  const trimmed = typeof value === 'string' ? value.trim() : '';
  if (!trimmed) {
    throw new TypeError(`${name} is required`);
  }
  return trimmed;
}

function requireSegment(name, value) {
  return encodeURIComponent(requireNonEmpty(name, value));
}

export function buildApiUrl(path, query, basePath = getBasePath()) {
  const cleanPath = String(path || '').replace(/^\/+/, '');
  const prefix = basePath.endsWith('/') ? basePath : `${basePath}/`;
  const search = new URLSearchParams();
  if (query && typeof query === 'object') {
    for (const [key, value] of Object.entries(query)) {
      if (value !== undefined && value !== null && value !== '') {
        search.set(key, String(value));
      }
    }
  }
  const qs = search.toString();
  const baseUrl = `${prefix}api/v1/${cleanPath}`;
  return qs ? `${baseUrl}?${qs}` : baseUrl;
}

export function createApiClient({
  fetchImpl = globalThis.fetch,
  getBasePathImpl = getBasePath,
  timeoutMs = defaultRequestTimeout,
} = {}) {
  if (typeof fetchImpl !== 'function') {
    throw new TypeError('fetch implementation is required');
  }

  async function requestJson(path, { query, signal } = {}) {
    const url = buildApiUrl(path, query, getBasePathImpl());
    const hasTimeout = Number.isFinite(timeoutMs) && timeoutMs > 0;
    const controller = hasTimeout ? new AbortController() : null;
    const onAbort = controller ? () => controller.abort(signal?.reason) : null;
    let timer;
    if (controller) {
      if (signal?.aborted) {
        controller.abort(signal.reason);
      } else {
        signal?.addEventListener('abort', onAbort, { once: true });
      }
      timer = setTimeout(() => controller.abort(new Error('Request timeout')), timeoutMs);
    }
    let response;
    let raw;
    try {
      response = await fetchImpl(url, {
        method: 'GET',
        headers: { Accept: 'application/json' },
        signal: controller ? controller.signal : signal,
      });
      raw = await response.text();
    } finally {
      if (timer !== undefined) clearTimeout(timer);
      if (signal && onAbort) signal.removeEventListener('abort', onAbort);
    }
    let payload = null;
    if (raw) {
      try {
        payload = JSON.parse(raw);
      } catch {
        throw new ApiClientError({
          status: response.status,
          reason: 'INVALID_JSON',
          message: `Invalid JSON response from ${url}`,
          url,
        });
      }
    }
    if (!response.ok || payload == null || typeof payload !== 'object') {
      const errorBody = payload && typeof payload === 'object' ? payload : {};
      throw new ApiClientError({
        status: response.status,
        code: errorBody.code,
        reason: errorBody.reason || (!response.ok ? 'HTTP_ERROR' : 'EMPTY_RESPONSE'),
        message: errorBody.message || response.statusText || `HTTP ${response.status}`,
        metadata: errorBody.metadata && typeof errorBody.metadata === 'object' ? errorBody.metadata : {},
        url,
      });
    }
    return payload;
  }

  return {
    async getOverviewInventory(options = {}) {
      return requestJson('overview/inventory', { signal: options.signal });
    },

    async getTelemetryTrends(query, options = {}) {
      if (!query || typeof query !== 'object') {
        throw new TypeError('trends query is required');
      }
      return requestJson('telemetry/trends', {
        query: {
          scope: requireNonEmpty('scope', query.scope),
          node: query.node,
          node_uid: query.nodeUid,
          device_id: query.deviceId,
          namespace: query.namespace,
          pod: query.pod,
          container: query.container,
          pod_uid: query.podUid,
          start: query.start,
          end: query.end,
          step: query.step,
        },
        signal: options.signal,
      });
    },

    async listNodes(query = {}, options = {}) {
      return requestJson('nodes', {
        query: {
          ip: query.ip,
          type: query.type,
          is_schedulable: query.isSchedulable,
        },
        signal: options.signal,
      });
    },

    async getNode(uid, options = {}) {
      return requestJson(`nodes/${requireSegment('uid', uid)}`, { signal: options.signal });
    },

    async listNodeContainers(uid, nodeName, options = {}) {
      return requestJson(`nodes/${requireSegment('uid', uid)}/containers`, {
        query: { node_name: requireNonEmpty('nodeName', nodeName) },
        signal: options.signal,
      });
    },

    async listDevices(query = {}, options = {}) {
      return requestJson('devices', {
        query: {
          id: query.id,
          type: query.type,
          node_name: query.nodeName,
          node_uid: query.nodeUid,
          provider: query.provider,
        },
        signal: options.signal,
      });
    },

    async getDevice(id, options = {}) {
      return requestJson('device', {
        query: {
          id: requireNonEmpty('id', id),
          node_uid: options.nodeUid,
        },
        signal: options.signal,
      });
    },

    async listContainers(query = {}, options = {}) {
      return requestJson('containers', {
        query: {
          name: query.name,
          node_name: query.nodeName,
          status: query.status,
          device_id: query.deviceId,
          node_uid: query.nodeUid,
          namespace: query.namespace,
          priority: query.priority,
          keyword: query.keyword,
          page: query.page,
          page_size: query.pageSize,
        },
        signal: options.signal,
      });
    },

    async getContainerRankings(options = {}) {
      return requestJson('containers/rankings', { signal: options.signal });
    },

    async getContainer(podUid, container, options = {}) {
      return requestJson(
        `containers/${requireSegment('podUid', podUid)}/${requireSegment('container', container)}`,
        {
          query: { device_id: options.deviceId },
          signal: options.signal,
        },
      );
    },

    async listWorkloadGroups(query = {}, options = {}) {
      return requestJson('workloads', {
        query: {
          status: query.status,
          namespace: query.namespace,
          node_name: query.nodeName,
          node_uid: query.nodeUid,
          device_id: query.deviceId,
          keyword: query.keyword,
          sort: query.sort,
          page: query.page,
          page_size: query.pageSize,
        },
        signal: options.signal,
      });
    },

    async getWorkloadGroup(uid, options = {}) {
      return requestJson(`workloads/${requireSegment('uid', uid)}`, {
        query: {
          device_id: options.deviceId,
          node_uid: options.nodeUid,
        },
        signal: options.signal,
      });
    },

    async getSchedulingPod(namespace, name, uid, options = {}) {
      return requestJson(
        `scheduling/pods/${requireSegment('namespace', namespace)}/${requireSegment('name', name)}`,
        {
          query: { uid: requireNonEmpty('uid', uid) },
          signal: options.signal,
        },
      );
    },

    async getDeviceConfig(options = {}) {
      return requestJson('device-config', { signal: options.signal });
    },

    async getAbout(options = {}) {
      return requestJson('about', { signal: options.signal });
    },
  };
}

const apiClient = typeof globalThis.fetch === 'function' ? createApiClient() : null;
export default apiClient;
