import { beforeAll, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { ReactNode } from 'react'
import { ToastProvider } from '@/components/ui/toast'
import { TooltipProvider } from '@/components/ui/tooltip'
import * as catalog from '@/lib/catalog'
import type { TableChange } from '@/lib/commits'
import type { TableMetadata, ViewMetadata } from '@/lib/iceberg'
import { RevertViewDialog } from '@/features/views/ViewEditors'
import type { TableCommit } from './CommitBar'
import { FastForwardDialog, MoveBranchDialog, RollbackDialog } from './EvolveDialogs'
import { MetadataCleanup, specsInUse } from './MetadataCleanup'
import { SnapshotsTab, type SnapshotActions } from './SnapshotsTab'

vi.mock('@/lib/catalog', async (orig) => ({ ...(await orig<typeof import('@/lib/catalog')>()), commitView: vi.fn(), inspectTable: vi.fn() }))

beforeAll(() => {
  globalThis.ResizeObserver ??= class {
    observe() {}
    unobserve() {}
    disconnect() {}
  } as unknown as typeof ResizeObserver
})

function wrap(ui: ReactNode) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <ToastProvider>
        <TooltipProvider>{ui}</TooltipProvider>
      </ToastProvider>
    </QueryClientProvider>,
  )
}

function fakeCommit(): TableCommit & { apply: ReturnType<typeof vi.fn> } {
  return { apply: vi.fn((_c: TableChange, onDone?: () => void) => onDone?.()), stage: vi.fn(), pending: false, error: null, conflict: false, reset: vi.fn(), reload: vi.fn() } as unknown as TableCommit & { apply: ReturnType<typeof vi.fn> }
}

const id = { namespace: ['ns'], name: 't' }
const snap = (sid: string, parent?: string) => ({
  'snapshot-id': sid,
  'parent-snapshot-id': parent,
  'timestamp-ms': Date.UTC(2026, 0, Number(sid)),
  'schema-id': 1,
  'manifest-list': `s3://w/t/metadata/snap-${sid}.avro`,
  summary: { operation: 'append', 'total-records': String(Number(sid) * 10) },
})

/** 1 ── 2 ── 3 (main) ── 5 (wap); 2 ── 4 (audit) */
function history(): TableMetadata {
  return {
    'format-version': 2,
    'table-uuid': 'u-1',
    location: 's3://w/t',
    'last-updated-ms': 0,
    'last-column-id': 1,
    'current-schema-id': 1,
    schemas: [
      { type: 'struct', 'schema-id': 0, fields: [{ id: 1, name: 'id', type: 'long', required: true }] },
      { type: 'struct', 'schema-id': 1, fields: [{ id: 1, name: 'id', type: 'long', required: true }] },
    ],
    'default-spec-id': 1,
    'partition-specs': [
      { 'spec-id': 0, fields: [] },
      { 'spec-id': 1, fields: [{ name: 'id_bucket', transform: 'bucket[8]', 'source-id': 1, 'field-id': 1000 }] },
    ],
    'current-snapshot-id': '3',
    refs: { main: { 'snapshot-id': '3', type: 'branch' }, audit: { 'snapshot-id': '4', type: 'branch' }, wap: { 'snapshot-id': '5', type: 'branch' } },
    snapshots: [snap('1'), snap('2', '1'), snap('3', '2'), snap('4', '2'), snap('5', '3')],
  } as unknown as TableMetadata
}

const lastChange = (c: { apply: ReturnType<typeof vi.fn> }) => c.apply.mock.calls.at(-1)![0] as TableChange

describe('snapshot actions', () => {
  it('offers rollback only for ancestors of main and "set as current" otherwise', async () => {
    const actions: SnapshotActions = { onRollback: vi.fn(), onMoveBranch: vi.fn(), onFastForward: vi.fn(), onCreateRef: vi.fn(), onEditRef: vi.fn(), onRemoveRef: vi.fn(), onExpire: vi.fn(), onViewAt: vi.fn() }
    wrap(<SnapshotsTab md={history()} actions={actions} />)
    const rows = within(screen.getByRole('list', { name: 'Snapshot history' })).getAllByRole('listitem')
    const row = (sid: string) => rows.find((r) => within(r).queryByText(sid))!
    await userEvent.click(within(row('1')).getAllByRole('button')[0])
    await userEvent.click(screen.getByRole('button', { name: 'Roll back to this snapshot' }))
    expect(actions.onRollback).toHaveBeenCalledWith('1')
    expect(screen.queryByRole('button', { name: 'Set as current snapshot' })).not.toBeInTheDocument()

    await userEvent.click(within(row('4')).getAllByRole('button')[0])
    expect(screen.queryByRole('button', { name: 'Roll back to this snapshot' })).not.toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'Set as current snapshot' }))
    expect(actions.onRollback).toHaveBeenCalledWith('4')
    await userEvent.click(screen.getByRole('button', { name: 'Move a branch here' }))
    expect(actions.onMoveBranch).toHaveBeenCalledWith('4')
  })

  it('hides every action without the actions prop', async () => {
    wrap(<SnapshotsTab md={history()} />)
    const rows = within(screen.getByRole('list', { name: 'Snapshot history' })).getAllByRole('listitem')
    await userEvent.click(within(rows[rows.length - 1]).getAllByRole('button')[0])
    expect(screen.queryByRole('button', { name: /Roll back|Set as current|Move a branch/ })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /^Actions for/ })).not.toBeInTheDocument()
  })
})

describe('branch dialogs', () => {
  it('rolls back to an ancestor', async () => {
    const commit = fakeCommit()
    wrap(<RollbackDialog md={history()} id={id} commit={commit} open onOpenChange={vi.fn()} snapshotId="1" />)
    expect(screen.getByRole('dialog', { name: 'Roll back to snapshot' })).toBeInTheDocument()
    expect(screen.getByText(/The 2 newer snapshots leave main/)).toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'Roll back main' }))
    expect(lastChange(commit).summary).toBe('Roll back main to snapshot 1')
  })

  it('warns that a snapshot that is not an ancestor is not a rollback', async () => {
    const commit = fakeCommit()
    wrap(<RollbackDialog md={history()} id={id} commit={commit} open onOpenChange={vi.fn()} snapshotId="4" />)
    expect(screen.getByRole('dialog', { name: 'Set current snapshot' })).toBeInTheDocument()
    expect(screen.getByRole('note')).toHaveTextContent(/Not an ancestor of the current snapshot, so this is not a rollback/)
    await userEvent.click(screen.getByRole('button', { name: 'Set as current' }))
    expect(lastChange(commit).updates).toEqual([{ action: 'set-snapshot-ref', 'ref-name': 'main', type: 'branch', 'snapshot-id': '4' }])
  })

  it('moves a chosen branch and explains the effect', async () => {
    const commit = fakeCommit()
    wrap(<MoveBranchDialog md={history()} id={id} commit={commit} open onOpenChange={vi.fn()} snapshotId="1" />)
    // audit is picked first (main has its own rollback action).
    expect(screen.getByRole('radio', { name: /audit/ })).toBeChecked()
    expect(screen.getByText(/Rolls audit back/)).toBeInTheDocument()
    await userEvent.click(screen.getByRole('radio', { name: /wap/ }))
    await userEvent.click(screen.getByRole('button', { name: 'Move wap' }))
    expect(lastChange(commit)).toMatchObject({ summary: 'Move branch wap to snapshot 1', requirements: [{ type: 'assert-table-uuid' }, { type: 'assert-ref-snapshot-id', ref: 'wap', 'snapshot-id': '5' }] })
  })

  it('fast-forwards only to descendants and says why the others are refused', async () => {
    const commit = fakeCommit()
    wrap(<FastForwardDialog md={history()} id={id} commit={commit} open onOpenChange={vi.fn()} branch="main" />)
    const wap = screen.getByRole('radio', { name: /wap/ })
    const audit = screen.getByRole('radio', { name: /audit/ })
    expect(wap).toBeChecked()
    expect(audit).toBeDisabled()
    expect(audit).toHaveAccessibleDescription(/main and audit have diverged/)
    await userEvent.click(screen.getByRole('button', { name: 'Fast-forward to wap' }))
    expect(lastChange(commit).updates).toEqual([{ action: 'set-snapshot-ref', 'ref-name': 'main', type: 'branch', 'snapshot-id': '5' }])
  })

  it('says when no reference is ahead', () => {
    wrap(<FastForwardDialog md={history()} id={id} commit={fakeCommit()} open onOpenChange={vi.fn()} branch="wap" />)
    expect(screen.getByText(/No branch or tag is ahead of wap/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Fast-forward' })).toBeDisabled()
  })
})

describe('metadata cleanup', () => {
  it('collects the spec ids of every manifest of every snapshot', async () => {
    const read = vi.fn(async (s: string) => ({ manifests: s === '1' ? [{ specId: 0 }] : [{ specId: 1 }, { specId: 1 }] }))
    expect(await specsInUse(history(), read)).toEqual({ used: [0, 1], snapshots: 5, manifests: 9 })
    expect(read).toHaveBeenCalledTimes(5)
  })

  it('offers unused schemas and, after reading the manifests, unused specs', async () => {
    vi.mocked(catalog.inspectTable).mockResolvedValue({ manifests: [{ specId: 1 }] } as unknown as catalog.InspectResult)
    const commit = fakeCommit()
    wrap(<MetadataCleanup cluster="c" wh="w" ns={['ns']} table="t" md={history()} id={id} commit={commit} />)
    expect(within(screen.getByRole('list', { name: 'Unused schemas' })).getByText('schema 0')).toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'Remove 1 schema…' }))
    await userEvent.click(within(screen.getByRole('dialog', { name: 'Remove 1 unused schema' })).getByRole('button', { name: 'Remove schemas' }))
    expect(lastChange(commit).updates).toEqual([{ action: 'remove-schemas', 'schema-ids': [0] }])

    await userEvent.click(screen.getByRole('button', { name: 'Check manifests' }))
    await waitFor(() => expect(screen.getByText('Checked the manifest lists of 5 snapshots.')).toBeInTheDocument())
    expect(catalog.inspectTable).toHaveBeenCalledWith('c', 'w', ['ns'], 't', { snapshot: '1', files: 0 })
    await userEvent.click(screen.getByRole('button', { name: 'Remove 1 spec…' }))
    await userEvent.click(within(screen.getByRole('dialog', { name: 'Remove 1 unused partition spec' })).getByRole('button', { name: 'Remove specs' }))
    expect(lastChange(commit).updates).toEqual([{ action: 'remove-partition-specs', 'spec-ids': [0] }])
  })

  it('offers nothing when the manifests cannot be read', async () => {
    vi.mocked(catalog.inspectTable).mockRejectedValue(new Error('Access Denied'))
    wrap(<MetadataCleanup cluster="c" wh="w" ns={['ns']} table="t" md={history()} id={id} commit={fakeCommit()} />)
    await userEvent.click(screen.getByRole('button', { name: 'Check manifests' }))
    await waitFor(() => expect(screen.getByText(/could not be read, so no spec is offered/)).toBeInTheDocument())
    expect(screen.queryByRole('button', { name: /Remove \d+ spec/ })).not.toBeInTheDocument()
  })
})

describe('view revert', () => {
  const view = {
    'view-uuid': 'v-1',
    'format-version': 1,
    location: 's3://w/v',
    'current-version-id': 2,
    schemas: [
      { type: 'struct', 'schema-id': 0, fields: [{ id: 1, name: 'a', type: 'long', required: false }] },
      { type: 'struct', 'schema-id': 1, fields: [{ id: 1, name: 'a', type: 'long', required: false }, { id: 2, name: 'b', type: 'long', required: false }] },
    ],
    versions: [
      { 'version-id': 1, 'timestamp-ms': 1, 'schema-id': 0, representations: [{ type: 'sql', dialect: 'spark', sql: 'SELECT a\nFROM t' }] },
      { 'version-id': 2, 'timestamp-ms': 2, 'schema-id': 1, representations: [{ type: 'sql', dialect: 'spark', sql: 'SELECT a, b\nFROM t' }] },
    ],
  } as unknown as ViewMetadata

  it('previews the change and commits set-current-view-version', async () => {
    vi.mocked(catalog.commitView).mockResolvedValue({ metadata: { ...view, 'current-version-id': 1 } } as never)
    const onOpenChange = vi.fn()
    wrap(<RevertViewDialog cluster="c" wh="w" ns={['ns']} view="v" md={view} versionId={1} open onOpenChange={onOpenChange} />)
    const diff = screen.getByLabelText('Changes to the spark SQL')
    expect(diff).toHaveTextContent('−SELECT a, b')
    expect(diff).toHaveTextContent('+SELECT a')
    expect(screen.getByText(/becomes schema 0/)).toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'Make v1 current' }))
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
    expect(catalog.commitView).toHaveBeenCalledWith('c', 'w', ['ns'], 'v', [{ type: 'assert-view-uuid', uuid: 'v-1' }], [{ action: 'set-current-view-version', 'view-version-id': 1 }])
  })
})
