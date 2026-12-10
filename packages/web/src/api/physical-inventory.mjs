import apiClient from './client.mjs';
import { physicalDeviceKey, readOverviewInventory } from './overview-inventory.mjs';
import { physicalModelDistribution } from './model-distribution.mjs';
import { matchDeviceRegistration, registrationDetail } from './device-detail-link.mjs';

export async function getPhysicalCardList(signal) {
  const [inventory, registrations] = await Promise.all([
    apiClient.getOverviewInventory({ signal }).then(readOverviewInventory),
    apiClient.listDevices({}, { signal }).catch(() => null),
  ]);
  if (!inventory.deviceCoverage.complete && !inventory.devices.length) {
    throw new Error('Physical inventory unavailable');
  }
  const byNode = new Map(inventory.nodes.map((node) => [node.name, node.uid]));
  const match = matchDeviceRegistration(Array.isArray(registrations?.list) ? registrations.list : []);
  const list = inventory.devices.map((device) => {
    const row = match({ ...device, nodeUid: byNode.get(device.node) }, device.deviceId);
    return {
      ...row,
      physicalKey: physicalDeviceKey(device),
      uuid: device.deviceId,
      nodeName: device.node,
      nodeUid: byNode.get(device.node),
      vendor: device.provider,
      type: device.model,
      health: device.healthy,
      utilizationRatio: device.utilizationRatio,
      memoryUsageRatio: device.memoryUsageRatio,
      detailTo: registrationDetail(row),
    };
  });
  return { list, models: physicalModelDistribution(inventory.devices, inventory.deviceCoverage) };
}

// Resolve confirmed health for registered devices using physical inventory.
// Registration payloads serialize omitted proto3 bool health as false.
export function resolveNodeDeviceHealth(devices = [], inventory) {
  const resolved = new Map();
  if (!inventory || !Array.isArray(devices) || !devices.length) return resolved;
  const match = matchDeviceRegistration(devices);
  const nodeByName = new Map(inventory.nodes.map((row) => [row.name, row]));
  for (const physical of inventory.devices) {
    const node = nodeByName.get(physical.node);
    if (!node?.uid) continue;
    const card = match({ ...physical, nodeUid: node.uid }, physical.deviceId);
    if (card) resolved.set(card.uuid, physical.healthy);
  }
  for (const card of devices) {
    if (!card?.uuid || resolved.has(card.uuid)) continue;
    const node = nodeByName.get(card.nodeName);
    if (!node?.uid || node.uid !== card.nodeUid) continue;
    // Ascend910C registers modules, so its node detail can show the module's own
    // registration. An unmatched physical ID provides no health evidence.
    if (card.vendor === 'Ascend' && card.type === 'Ascend910C') {
      resolved.set(card.uuid, card.health);
    }
  }
  return resolved;
}

// The registration detail returns a boolean even when its health field was absent.
export async function getDetailHealth(card, signal, client = apiClient) {
  const inventory = readOverviewInventory(await client.getOverviewInventory({ signal }));
  const resolved = resolveNodeDeviceHealth([card], inventory);
  return resolved.has(card?.uuid) ? { health: resolved.get(card.uuid) } : {};
}
