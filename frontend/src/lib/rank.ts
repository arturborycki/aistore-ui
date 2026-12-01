/**
 * Picks the `limit` best matches of `query` among `items`, so a large catalog
 * does not hand thousands of entries to the command palette. Ranking: exact
 * name, name prefix, name substring, path substring, then in-order letters of
 * the path (fuzzy); shorter paths first within a rank. An empty query keeps
 * the first `limit` items in their original order.
 */
export function rankMatches<T>(items: T[], query: string, key: (item: T) => { name: string; path: string }, limit: number): T[] {
  const q = query.trim().toLowerCase()
  if (!q) return items.slice(0, limit)
  const letters = q.replace(/\s+/g, '')
  const scored: { item: T; score: number; len: number }[] = []
  for (const item of items) {
    const { name, path } = key(item)
    const n = name.toLowerCase()
    const p = path.toLowerCase()
    const score = n === q ? 5 : n.startsWith(q) ? 4 : n.includes(q) ? 3 : p.includes(q) ? 2 : subsequence(letters, p) ? 1 : 0
    if (score) scored.push({ item, score, len: p.length })
  }
  scored.sort((a, b) => b.score - a.score || a.len - b.len)
  return scored.slice(0, limit).map((s) => s.item)
}

function subsequence(q: string, s: string) {
  let i = 0
  for (let j = 0; j < s.length && i < q.length; j++) if (s[j] === q[i]) i++
  return i === q.length
}
