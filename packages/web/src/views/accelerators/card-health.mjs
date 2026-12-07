export const healthLabels = { healthy: 'card.normal', unhealthy: 'card.abnormal', unknown: 'card.unknown' };
const icons = { healthy: 'status-schedulable', unhealthy: 'status-unschedulable', unknown: 'status-unmanaged' };

export function cardHealth({ health, isExternal, physicalKey }) {
  if ((isExternal && !physicalKey) || typeof health !== 'boolean') return 'unknown';
  return health ? 'healthy' : 'unhealthy';
}

export function cardHealthDisplay(card, t) {
  const key = cardHealth(card);
  return { icon: icons[key], text: t(healthLabels[key]) };
}

export function countCardsBy(cards = [], keyOf) {
  const counts = new Map();
  for (const card of cards) counts.set(keyOf(card), (counts.get(keyOf(card)) ?? 0) + 1);
  return counts;
}

export function countCardNodeOptions(cards = [], type) {
  return countCardsBy(cards.filter((card) => !type || card.type === type), (card) => card.nodeName);
}

export function createCardTypeOptionCounter(cards = [], { nodeName, rawNodes = [], optionsReady = false } = {}) {
  const all = countCardsBy(cards, (card) => card.type);
  const onNode = nodeName ? countCardsBy(cards.filter((card) => card.nodeName === nodeName), (card) => card.type) : all;
  const node = rawNodes.find((item) => item.name === nodeName);
  // Picking a type drops a node that does not carry it, as pruneNodeScopeByType does.
  const keepsNode = (type) => !nodeName || !optionsReady || Boolean(node?.types.includes(type));
  return (type) => ((keepsNode(type) ? onNode : all).get(type) ?? 0);
}
