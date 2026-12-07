import { Field, Input } from '@/components/ui/input'
import { Checkbox } from '@/components/ui/switch'
import { TagInput } from '@/components/ui/tag-input'
import {
  DEFAULT_AGGREGATIONS,
  DEFAULT_TIME_GRANULARITIES,
  DESIRED_DIRECTIONS,
  SPEC_VERSION,
  withMetadata,
  type DefaultAggregation,
  type DefaultTimeGranularity,
  type DesiredDirection,
  type FieldMetadata,
  type MetricMetadata,
} from '@/lib/ossie'

const selectClass = 'h-8 rounded-[var(--radius-control)] border border-border-control bg-bg px-2 text-[12.5px] disabled:opacity-50'
const label = (v: string) => v.replace(/_/g, ' ')

type Props =
  | { kind: 'field'; metadata: FieldMetadata | undefined; onMetadata: (m: FieldMetadata | undefined) => void }
  | { kind: 'metric'; metadata: MetricMetadata | undefined; onMetadata: (m: MetricMetadata | undefined) => void }

/**
 * Edits the Ossie 0.3.0.dev0 presentation properties of a field or metric:
 * display_name and extended_metadata. None of them changes query results.
 * Models of an older version can only clear what they already have.
 */
export function PresentationEditor({
  subject,
  displayName,
  onDisplayName,
  supported,
  ...p
}: Props & { subject: string; displayName: string | undefined; onDisplayName: (v: string | undefined) => void; supported: boolean }) {
  const meta = p.metadata
  const off = (set: boolean) => !supported && !set
  const hint = supported ? undefined : `Needs Ossie ${SPEC_VERSION}; upgrade the model on the Overview tab.`
  return (
    <div className="flex flex-col gap-3">
      <Field label="Display name" hint={hint ?? 'Shown to users in place of the name. References keep using the name.'}>
        {(f) => <Input {...f} value={displayName ?? ''} disabled={off(!!displayName)} placeholder={subject} onChange={(e) => onDisplayName(e.target.value || undefined)} />}
      </Field>
      <div className="flex flex-col gap-1.5">
        <span className="text-[12px] font-medium">Group labels</span>
        <TagInput
          label={`Group labels of ${subject}`}
          placeholder="e.g. Revenue"
          disabled={off(!!meta?.group_labels?.length)}
          value={meta?.group_labels ?? []}
          onChange={(g) => (p.kind === 'field' ? p.onMetadata(withMetadata(p.metadata, { group_labels: g })) : p.onMetadata(withMetadata(p.metadata, { group_labels: g })))}
        />
      </div>
      {p.kind === 'field' ? (
        <div className="grid gap-3 sm:grid-cols-2">
          <Field label="Default aggregation">
            {(f) => (
              <select
                {...f}
                className={selectClass}
                disabled={off(!!p.metadata?.default_aggregation)}
                value={p.metadata?.default_aggregation ?? ''}
                onChange={(e) => p.onMetadata(withMetadata(p.metadata, { default_aggregation: (e.target.value || undefined) as DefaultAggregation | undefined }))}
              >
                <option value="">No preference</option>
                {DEFAULT_AGGREGATIONS.map((a) => (
                  <option key={a} value={a}>
                    {a === 'none' ? 'none (do not aggregate)' : label(a)}
                  </option>
                ))}
              </select>
            )}
          </Field>
          <Field label="Default time granularity">
            {(f) => (
              <select
                {...f}
                className={selectClass}
                disabled={off(!!p.metadata?.default_time_granularity)}
                value={p.metadata?.default_time_granularity ?? ''}
                onChange={(e) => p.onMetadata(withMetadata(p.metadata, { default_time_granularity: (e.target.value || undefined) as DefaultTimeGranularity | undefined }))}
              >
                <option value="">No preference</option>
                {DEFAULT_TIME_GRANULARITIES.map((g) => (
                  <option key={g} value={g}>
                    {g === 'auto' ? 'auto (from the time range)' : g}
                  </option>
                ))}
              </select>
            )}
          </Field>
        </div>
      ) : (
        <Field label="Desired direction">
          {(f) => (
            <select
              {...f}
              className={selectClass}
              disabled={off(!!p.metadata?.desired_direction)}
              value={p.metadata?.desired_direction ?? ''}
              onChange={(e) => p.onMetadata(withMetadata(p.metadata, { desired_direction: (e.target.value || undefined) as DesiredDirection | undefined }))}
            >
              <option value="">Not set</option>
              {DESIRED_DIRECTIONS.map((d) => (
                <option key={d} value={d}>
                  {label(d)}
                </option>
              ))}
            </select>
          )}
        </Field>
      )}
      <label className="flex items-center gap-2 text-[12.5px]">
        <Checkbox
          label={`Hide ${subject} from field lists`}
          disabled={off(!!meta?.hidden)}
          checked={!!meta?.hidden}
          onCheckedChange={(v) => (p.kind === 'field' ? p.onMetadata(withMetadata(p.metadata, { hidden: v })) : p.onMetadata(withMetadata(p.metadata, { hidden: v })))}
        />
        Hidden from field lists <span className="text-[11.5px] text-subtle">(still queryable; not access control)</span>
      </label>
    </div>
  )
}
