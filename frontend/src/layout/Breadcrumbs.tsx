import { Fragment, type ReactNode } from 'react'
import { Link, useLocation, useNavigate, useParams } from 'react-router'
import { ChevronRight, Ellipsis } from 'lucide-react'
import { cn } from '@/lib/cn'
import { decodeNamespaceParam } from '@/lib/namespace'
import { Menu, MenuContent, MenuItem, MenuTrigger } from '@/components/ui/dropdown'
import { EntityIcon } from '@/components/ui/entity-icon'
import { paths } from './paths'

export function Breadcrumbs({ cluster }: { cluster: string }) {
  const { wh, ns, table, view, model } = useParams()
  const location = useLocation()
  const navigate = useNavigate()
  const levels = decodeNamespaceParam(ns)
  const crumbs: { to: string; label: ReactNode }[] = []

  if (location.pathname.endsWith('/activity')) crumbs.push({ to: paths.activity(cluster), label: 'Activity' })
  else if (location.pathname.endsWith('/sessions')) crumbs.push({ to: paths.sessions(cluster), label: 'Sessions' })
  else if (location.pathname.endsWith('/warehouses') || wh) crumbs.push({ to: paths.warehouses(cluster), label: 'Warehouses' })
  else crumbs.push({ to: paths.overview(cluster), label: 'Overview' })

  if (wh) {
    crumbs.push({
      to: paths.warehouse(cluster, wh),
      label: (
        <span className="flex items-center gap-1.5">
          <EntityIcon kind="warehouse" className="size-3.5" />
          {wh}
        </span>
      ),
    })
    levels.forEach((level, i) =>
      crumbs.push({
        to: paths.namespace(cluster, wh, levels.slice(0, i + 1)),
        label: (
          <span className="flex items-center gap-1.5">
            <EntityIcon kind="namespace" className="size-3.5" />
            {level}
          </span>
        ),
      }),
    )
    if (model) {
      crumbs.push({
        to: paths.model(cluster, wh, levels, model),
        label: (
          <span className="flex items-center gap-1.5">
            <EntityIcon kind="model" className="size-3.5" />
            {model}
          </span>
        ),
      })
    }
    if (table || view) {
      const kind = table ? 'table' : 'view'
      const name = (table ?? view)!
      crumbs.push({
        to: table ? paths.table(cluster, wh, levels, name) : paths.view(cluster, wh, levels, name),
        label: (
          <span className="flex items-center gap-1.5">
            <EntityIcon kind={kind} className="size-3.5" />
            {name}
          </span>
        ),
      })
    }
  }

  // On small screens deep paths collapse to "… › current page"; the "…" menu lists the ancestors.
  const collapse = crumbs.length > 2
  const ancestors = crumbs.slice(0, -1)
  return (
    <nav aria-label="Breadcrumb" className="min-w-0">
      <ol className="flex min-w-0 items-center gap-1 text-[13px]">
        {collapse && (
          <li className="shrink-0 sm:hidden">
            <Menu>
              <MenuTrigger asChild>
                <button type="button" aria-label={`Show ${ancestors.length} parent levels`} className="flex h-6 items-center rounded px-1.5 text-muted hover:bg-surface hover:text-fg">
                  <Ellipsis className="size-4" />
                </button>
              </MenuTrigger>
              <MenuContent align="start">
                {ancestors.map((c, i) => (
                  <MenuItem key={i} onSelect={() => navigate(c.to)}>
                    <span className="truncate" style={{ paddingLeft: i * 10 }}>
                      {c.label}
                    </span>
                  </MenuItem>
                ))}
              </MenuContent>
            </Menu>
          </li>
        )}
        {crumbs.map((c, i) => {
          const last = i === crumbs.length - 1
          const hideSmall = collapse && !last
          return (
            <Fragment key={i}>
              {i > 0 && <ChevronRight className={cn('size-3.5 shrink-0 text-subtle', hideSmall && 'max-sm:hidden')} aria-hidden />}
              <li className={cn('min-w-0', hideSmall && 'max-sm:hidden')}>
                {last ? (
                  <span aria-current="page" className="block truncate font-medium text-fg">
                    {c.label}
                  </span>
                ) : (
                  <Link to={c.to} className="block truncate text-muted hover:text-fg">
                    {c.label}
                  </Link>
                )}
              </li>
            </Fragment>
          )
        })}
      </ol>
    </nav>
  )
}
