/**
 * Source columns of partition and sort fields. Format v3 adds multi-argument
 * transforms, whose fields carry `source-ids` instead of `source-id` ("For
 * partition fields with a transform with a single argument, only source-id is
 * written. In case of a multi-argument transform, only source-ids is
 * written." — Iceberg spec, partition and sort field JSON).
 */
import { transformLabel } from './iceberg'

interface WithSources {
  transform: string
  'source-id'?: number
  'source-ids'?: number[]
}

/** The field's source column ids, in argument order (empty if malformed). */
export function sourceIdsOf(f: WithSources): number[] {
  if (typeof f['source-id'] === 'number') return [f['source-id']]
  return Array.isArray(f['source-ids']) ? f['source-ids'].filter((x) => typeof x === 'number') : []
}

/** True for a field of a multi-argument transform (more than one source column). */
export function isMultiArg(f: WithSources): boolean {
  return f['source-id'] == null && sourceIdsOf(f).length !== 1
}

/**
 * The single source column of a one-argument field, or undefined for a
 * multi-argument one.
 */
export function singleSourceId(f: WithSources): number | undefined {
  const ids = sourceIdsOf(f)
  return ids.length === 1 ? ids[0] : undefined
}

/**
 * Human-readable expression: `day(ts)`, `bucket(16, id)`, or for a
 * multi-argument transform `bucket(16, a, b)` / `zorder(a, b)`.
 */
export function fieldExpression(f: WithSources, name: (id: number) => string): string {
  const ids = sourceIdsOf(f)
  return transformLabel(f.transform, ids.length ? ids.map(name).join(', ') : '?')
}

/**
 * Why the layout (partition spec or sort order) cannot be edited here, or
 * null: the editors handle one source column per field, so re-writing a
 * multi-argument field would drop its other arguments.
 */
export function layoutEditBlocked(fields: WithSources[] | undefined, what: 'partition spec' | 'sort order'): string | null {
  const multi = (fields ?? []).filter(isMultiArg)
  if (!multi.length) return null
  return `The current ${what} uses a multi-argument transform (${multi.map((f) => f.transform).join(', ')}), which this editor cannot keep. Change it with an engine that supports Iceberg v3 multi-argument transforms.`
}
