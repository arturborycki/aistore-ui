import { afterEach, describe, expect, it, vi } from 'vitest'
import { useState, type ReactNode } from 'react'
import { act, render, renderHook, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createMemoryRouter, RouterProvider } from 'react-router'
import { TooltipProvider } from '@/components/ui/tooltip'
import { ossie, semanticKeys, withSql, type OssieModel } from '@/lib/ossie'
import { MetricsPanel } from './MetricsPanel'
import { useModelEditor } from './useModelEditor'
import { YamlPanel } from './YamlPanel'

const baseModel = (): OssieModel => ({
  version: '0.1',
  name: 'sales',
  datasets: [],
  metrics: [
    { name: 'revenue', expression: withSql(undefined, 'SUM(1)') },
    { name: 'new_metric', expression: withSql(undefined, '') },
  ],
})

afterEach(() => vi.restoreAllMocks())

describe('MetricsPanel', () => {
  function Harness() {
    const [model, setModel] = useState(baseModel)
    const [sel, setSel] = useState(0)
    return (
      <TooltipProvider>
        <MetricsPanel model={model} setDraft={setModel} problems={[]} selected={sel} onSelect={setSel} />
        <output aria-label="Metric names">{(model.metrics ?? []).map((m) => m.name).join(',')}</output>
      </TooltipProvider>
    )
  }

  it('shows the next metric’s name after a removal and does not rename it on blur', async () => {
    render(<Harness />)
    const name = () => screen.getByLabelText('Name')
    expect(name()).toHaveValue('revenue')

    await userEvent.click(screen.getByRole('button', { name: 'Remove metric' }))
    expect(name()).toHaveValue('new_metric')

    await userEvent.click(name())
    await userEvent.tab()
    expect(screen.getByLabelText('Metric names')).toHaveTextContent(/^new_metric$/)
  })
})

describe('YamlPanel', () => {
  const qcWrap = (children: ReactNode) => (
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <TooltipProvider>{children}</TooltipProvider>
    </QueryClientProvider>
  )

  it('keeps showing the last rendering while the draft re-renders, and disables Copy until there is one', async () => {
    let releaseFirst: (y: string) => void = () => {}
    const render$ = vi.spyOn(ossie, 'render').mockImplementation((_c, m) =>
      m.description === 'second' ? new Promise(() => {}) : new Promise<string>((r) => (releaseFirst = r)),
    )
    vi.spyOn(ossie, 'yaml').mockResolvedValue('saved: yaml\n')

    const props = { cluster: 'dev', wh: 'wh', ns: ['ns'], name: 'sales', dirty: true, onApply: () => {} }
    const view = render(qcWrap(<YamlPanel {...props} draft={baseModel()} />))
    await userEvent.click(screen.getByRole('button', { name: 'YAML' }))

    await waitFor(() => expect(render$).toHaveBeenCalledTimes(1))
    expect(screen.getByRole('button', { name: 'Copy YAML' })).toBeDisabled()
    act(() => releaseFirst('first: yaml\n'))
    await waitFor(() => expect(screen.getByLabelText('Model YAML')).toHaveTextContent('first: yaml'))
    expect(screen.getByRole('button', { name: 'Copy YAML' })).toBeEnabled()

    view.rerender(qcWrap(<YamlPanel {...props} draft={{ ...baseModel(), description: 'second' }} />))
    await waitFor(() => expect(render$).toHaveBeenCalledTimes(2))
    expect(screen.getByLabelText('Model YAML')).toHaveTextContent('first: yaml')
    expect(screen.getByRole('button', { name: 'Copy YAML' })).toBeEnabled()
  })
})

describe('useModelEditor', () => {
  it('invalidates the saved YAML after a save', async () => {
    const model = baseModel()
    vi.spyOn(ossie, 'get').mockResolvedValue({ model, etag: 'e1', lastModified: new Date().toISOString(), key: 'k', problems: [] })
    vi.spyOn(ossie, 'validate').mockResolvedValue([])
    vi.spyOn(ossie, 'save').mockImplementation(async (_c, _w, _n, _m, m) => ({ etag: 'e2', model: m, problems: [] }))

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const yamlKey = semanticKeys.yaml('dev', 'wh', ['ns'], 'sales', 'latest')
    qc.setQueryData(yamlKey, 'before the save\n')

    function Wrapper({ children }: { children: ReactNode }) {
      const [router] = useState(() => createMemoryRouter([{ path: '*', element: children }]))
      return (
        <QueryClientProvider client={qc}>
          <RouterProvider router={router} />
        </QueryClientProvider>
      )
    }
    const ns = ['ns']
    const { result } = renderHook(() => useModelEditor('dev', 'wh', ns, 'sales'), { wrapper: Wrapper })

    await waitFor(() => expect(result.current.draft).not.toBeNull())
    act(() => result.current.setDraft((m) => ({ ...m, description: 'changed' })))
    await waitFor(() => expect(result.current.dirty).toBe(true))
    expect(qc.getQueryState(yamlKey)?.isInvalidated).toBe(false)

    await act(() => result.current.save.mutateAsync())
    expect(qc.getQueryState(yamlKey)?.isInvalidated).toBe(true)
    expect(result.current.dirty).toBe(false)
  })
})
