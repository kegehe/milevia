/** 只按服务端 ID 去重，不能按 type/projectId 吞掉连续的真实变更。 */
export function createStateEventDeduper(capacity = 1024) {
  const seen = new Set<string>();
  return (event: { id?: string }): boolean => {
    if (!event.id) return true; // 兼容旧服务端。
    if (seen.has(event.id)) return false;
    seen.add(event.id);
    if (seen.size > capacity) seen.delete(seen.values().next().value!);
    return true;
  };
}
