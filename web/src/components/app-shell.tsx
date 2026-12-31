import { Link, useNavigate } from '@tanstack/react-router'
import { useTranslation } from 'react-i18next'
import { ChevronDown, LogOut, Radio } from 'lucide-react'
import { DropdownMenu } from 'radix-ui'
import type { ReactNode } from 'react'

import { LanguageSwitch } from '@/components/language-switch'
import { Button } from '@/components/ui/button'
import type { Identity, Role } from '@/lib/api'
import { useBreadcrumbDetail } from '@/lib/breadcrumb'
import { signOutErrorText } from '@/lib/errors'
import { NAV, breadcrumbFor, visibleTo } from '@/lib/nav'
import { useLogout } from '@/lib/session'
import type { StreamStatus } from '@/lib/use-event-stream'
import { cn } from '@/lib/utils'

/**
 * Application shell: 220px sidebar, 48px topbar carrying the breadcrumb and,
 * for an agent, their softphone controls, or for a supervisor what they monitor.
 */
export function AppShell({
  user,
  streamStatus,
  pathname,
  softphone,
  deviceState,
  isOnCall,
  children,
}: {
  user: Identity
  streamStatus: StreamStatus
  pathname: string
  /** The agent's call controls, or the call a supervisor monitors, inline in the topbar. */
  softphone?: ReactNode
  /**
   * Whether this account's phone is reachable, shown as a dot on the avatar.
   * Only an account with an agent identity has a phone, whatever its role, so
   * it is absent for everyone else.
   */
  deviceState?: DeviceState
  /** Whether this account's agent is on a call, which refuses signing out. */
  isOnCall?: boolean
  children: ReactNode
}) {
  const { t } = useTranslation()

  return (
    <div className="flex h-screen">
      <aside className="flex w-[220px] shrink-0 flex-col border-r bg-card">
        <div className="flex h-12 shrink-0 items-center px-4 text-sm font-semibold">
          {t('app.name')}
        </div>
        <nav className="flex-1 overflow-y-auto px-2 pb-4">
          {NAV.map((group) => {
            const items = group.items.filter(
              (item) => visibleTo(user.role, item) && item.isReady,
            )
            if (items.length === 0) return null
            return (
              <div key={group.labelKey + group.roleHome} className="mb-3">
                <div className="px-2 py-1 text-xs uppercase tracking-wide text-muted-foreground">
                  {t(group.labelKey)}
                </div>
                {items.map((item) => (
                  <Link
                    key={item.to}
                    to={item.to}
                    className="flex h-8 items-center gap-2 rounded-md px-2 text-sm text-foreground hover:bg-muted"
                    // A role index (/agent, /supervisor, /admin) is a prefix of
                    // every page under it, so it only lights up on itself.
                    activeOptions={{ exact: item.to === group.roleHome }}
                    activeProps={{ className: 'bg-primary/6 text-primary' }}
                  >
                    <item.icon className="size-4" />
                    {t(item.labelKey)}
                  </Link>
                ))}
              </div>
            )
          })}
        </nav>
      </aside>

      <div className="flex min-w-0 flex-1 flex-col">
        {/* pr-14 keeps the top-right corner clear: the web-sip-phone extension
            docks its 36px widget there, 8px from each edge, and would otherwise
            sit on the user menu. 56px is that 44px plus a 12px gap. Every role
            keeps it: index.html hides the widget on a page without a phone, but
            a ringing or live call shows it on every tab, an administrator's too. */}
        <header className="flex h-12 shrink-0 items-center gap-4 border-b bg-card pl-6 pr-14">
          <Breadcrumb pathname={pathname} role={user.role} />
          {softphone}
          <div className="ml-auto flex shrink-0 items-center gap-2">
            {/* With the softphone slot filled the header is short of room
                below xl, so these two drop their text and keep their icon. */}
            <StreamIndicator status={streamStatus} isCollapsible={Boolean(softphone)} />
            <LanguageSwitch isCollapsible={Boolean(softphone)} />
            <UserMenu user={user} deviceState={deviceState} isOnCall={isOnCall} />
          </div>
        </header>

        <main className="min-w-0 flex-1 overflow-y-auto p-6">{children}</main>
      </div>
    </div>
  )
}

/**
 * Group / Section / Detail, derived from the nav config. Clickable segments are
 * secondary and turn accent on hover; the current one is primary and inert.
 */
function Breadcrumb({ pathname, role }: { pathname: string; role: Role }) {
  const { t } = useTranslation()
  const detail = useBreadcrumbDetail()
  const crumbs = breadcrumbFor(pathname, role, detail)

  // The softphone bar carries shrink-[10000], so it takes the whole of a
  // shortfall (down to its floor) and this keeps its natural width; only once
  // the bar can give no more does the last segment truncate, or when a
  // record's name is long enough to need the room alone. Flex shares a
  // shortfall by factor x base size, and Chrome lays out in 1/64px: at
  // shrink-[100] this still took about 1/500 of it, a few units short of its
  // text, and `truncate` swapped the last character for an ellipsis while the
  // bar had room to give. At 10000 its share of any shortfall the bar can
  // absorb (96px) is under 1/64px. Whatever still does not fit is clipped,
  // never painted over the bar. A factor under 1 would not do: flex scales
  // the free space by it.
  return (
    <div className="flex min-w-0 items-center gap-1.5 overflow-hidden text-sm">
      {crumbs.map((crumb, index) => {
        // A record's own name is text the operator gave it, never a key.
        const text = crumb.labelKey ? t(crumb.labelKey) : (crumb.label ?? '')
        const isLast = index === crumbs.length - 1
        return (
          <span
            key={(crumb.labelKey ?? crumb.label) + String(index)}
            className={cn('flex items-center gap-1.5', isLast ? 'min-w-0' : 'shrink-0')}
          >
            {index > 0 && <span className="text-muted-foreground/50">/</span>}
            {crumb.to ? (
              <Link to={crumb.to} className="text-muted-foreground hover:text-primary">
                {text}
              </Link>
            ) : (
              <span className="truncate font-medium" title={text}>
                {text}
              </span>
            )}
          </span>
        )
      })}
    </div>
  )
}

export type DeviceState = 'reachable' | 'unreachable'

const DEVICE_DOT_COLOR: Record<DeviceState, string> = {
  reachable: 'var(--state-available)',
  unreachable: 'var(--state-offline)',
}

function UserMenu({
  user,
  deviceState,
  isOnCall,
}: {
  user: Identity
  deviceState?: DeviceState
  isOnCall?: boolean
}) {
  const { t } = useTranslation()
  const navigate = useNavigate()
  const logout = useLogout()

  const initials = user.displayName
    .split(/\s+/)
    .map((part) => part[0])
    .join('')
    .slice(0, 2)
    .toUpperCase()

  return (
    <div className="relative">
      <DropdownMenu.Root>
        <DropdownMenu.Trigger asChild>
          <Button variant="ghost" className="px-1.5">
            <span className="relative">
              <span className="flex size-6 items-center justify-center rounded-full bg-primary/8 text-xs font-medium text-primary">
                {initials}
              </span>
              {deviceState && (
                <span
                  className="absolute -right-0.5 -top-0.5 size-2 rounded-full border border-card"
                  style={{ backgroundColor: DEVICE_DOT_COLOR[deviceState] }}
                  title={t(`device.${deviceState}`)}
                />
              )}
            </span>
            <ChevronDown className="size-4 text-muted-foreground" />
          </Button>
        </DropdownMenu.Trigger>
        <DropdownMenu.Portal>
          <DropdownMenu.Content
            align="end"
            sideOffset={4}
            className="z-50 min-w-44 rounded-md border bg-popover p-1 text-sm shadow-md"
          >
            <div className="px-2 py-1.5">
              <div className="font-medium">{user.displayName}</div>
              <div className="text-xs text-muted-foreground">{user.username}</div>
            </div>
            <div className="my-1 h-px bg-border" />
            <DropdownMenu.Item
              className="flex cursor-default items-center gap-2 rounded-sm px-2 py-1.5 outline-none data-[highlighted]:bg-muted data-disabled:opacity-50"
              disabled={isOnCall}
              onSelect={() =>
                logout.mutate(undefined, { onSuccess: () => void navigate({ to: '/login' }) })
              }
            >
              <LogOut className="size-4" />
              {t('common.signOut')}
            </DropdownMenu.Item>
            {isOnCall && (
              <p className="px-2 py-1 text-xs text-muted-foreground">{t('errors.AGENT_ON_CALL')}</p>
            )}
          </DropdownMenu.Content>
        </DropdownMenu.Portal>
      </DropdownMenu.Root>
      {logout.isError && (
        <p
          role="alert"
          className="absolute right-0 top-full z-50 mt-1 w-52 rounded-md border bg-popover p-2 text-xs shadow-md"
          style={{ color: 'var(--state-breach)' }}
        >
          {signOutErrorText(logout.error, t)}
        </p>
      )}
    </div>
  )
}

/**
 * Health of the data stream between this browser and the server.
 *
 * Deliberately not a green status dot: the softphone extension shows its own
 * registration dot in the same corner, and two adjacent green dots meaning
 * different things is worse than no indicator. Monochrome at rest, amber only
 * when the stream is degraded.
 */
function StreamIndicator({
  status,
  isCollapsible,
}: {
  status: StreamStatus
  /** Below xl the text collapses to the icon; it stays readable to a screen reader. */
  isCollapsible: boolean
}) {
  const { t } = useTranslation()
  if (status === 'connected') {
    return (
      <div
        className="flex items-center gap-1 text-xs text-muted-foreground"
        title={t('stream.connectedHint')}
      >
        <Radio className="size-3" />
        <span className={cn(isCollapsible && 'max-xl:sr-only')}>{t('stream.connected')}</span>
      </div>
    )
  }
  return (
    <div
      className="flex items-center gap-1 text-xs"
      style={{ color: 'var(--state-ringing)' }}
      title={t('stream.degradedHint')}
    >
      <Radio className={cn('size-3', status === 'reconnecting' && 'animate-pulse')} />
      <span className={cn(isCollapsible && 'max-xl:sr-only')}>
        {t(status === 'reconnecting' ? 'stream.reconnecting' : 'stream.offline')}
      </span>
    </div>
  )
}
