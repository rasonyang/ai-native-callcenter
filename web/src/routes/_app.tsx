import { useEffect, useState } from 'react'
import { Outlet, createFileRoute, isRedirect, redirect, useNavigate, useRouterState } from '@tanstack/react-router'

import { InShellProvider, RouteError } from '@/components/route-error'
import { AppShell, type DeviceState } from '@/components/app-shell'
import { BreadcrumbDetailProvider } from '@/lib/breadcrumb'
import { MonitoringStrip } from '@/components/monitoring-strip'
import { PhoneOnboarding } from '@/components/phone-onboarding'
import { SoftphoneBar } from '@/components/softphone-bar'
import { useMonitoring, usePresence } from '@/lib/agent'
import type { Presence } from '@/lib/api'
import { cachedSession, loadSession, useSession } from '@/lib/session'
import { PhoneBridgeProvider, usePhoneBridgeValue } from '@/lib/phone-bridge'
import { EventStreamProvider, useEventStream } from '@/lib/use-event-stream'

/**
 * How long a user proved signed in may be taken without asking `/me` again.
 * It covers a hand-off, not a stay: the entry route and the sign-in form both
 * prove the session and then navigate straight here, and asking again would
 * put a second round trip in front of the layout and the phone's first hello
 * (#292, #324). A navigation that comes later than that asks. It is one of
 * three places a session that expired or was revoked under an open tab is
 * caught: the layout also asks `/me` every `SESSION_POLL_MS`, and any request
 * answered 401 `SESSION_EXPIRED` ends the session at once (#218).
 */
const SESSION_HANDOFF_MS = 3_000

/**
 * Authenticated layout. Everything below this route needs a session, so the
 * check happens once here rather than in every page.
 */
export const Route = createFileRoute('/_app')({
  beforeLoad: async ({ context }) => {
    try {
      const user = await loadSession(context.queryClient, { reuseProvedWithinMs: SESSION_HANDOFF_MS })
      if (!user) throw redirect({ to: '/login' })
      return { user, sessionCheckFailure: undefined }
    } catch (error) {
      // A 401 comes back as null above, so this is a check that failed for any
      // other reason. Where this tab already proved a user, the layout is on
      // screen with an agent's call controls in it: throwing would unmount it
      // (and with it the phone), so the failure rides along as context and the
      // layout shows it in place of the page. With nobody proved there is no
      // shell to keep, and the error is the route's.
      const user = cachedSession(context.queryClient)
      if (isRedirect(error) || !user) throw error
      return { user, sessionCheckFailure: error }
    }
  },
  component: AppLayout,
})

function AppLayout() {
  const { sessionCheckFailure } = Route.useRouteContext()
  // Polled, so a session that ends under an open tab is noticed by a tab
  // nobody is touching; see `SESSION_POLL_MS`.
  const { data: user } = useSession({ isEnabled: sessionCheckFailure === undefined, isPolling: true })
  const navigate = useNavigate()
  const { status, listeners } = useEventStream(Boolean(user))
  const pathname = useRouterState({ select: (state) => state.location.pathname })
  // The agent cockpit, which is the agent's workspace on every page. Two
  // things belong to it and to nothing else, so they share this one
  // condition: the queues' controls (the softphone bar), and phone setup
  // blocking the screen until it is done, since nothing in the cockpit works
  // without a phone. The phone itself does not follow it but presence, below:
  // a supervisor with an identity has a phone, never signed in to the queues
  // and never blocked by its setup.
  const hasCockpit = user?.role === 'AGENT'
  // Whoever has an agent identity has a phone, whatever their role: presence
  // answers for them (a supervisor's too, signed in to the queues or not),
  // and a 403 resolves to null for an account with no identity. Only a phone
  // owner's page talks to the extension or mints a SIP session. The context
  // is still provided to everyone below, because signing out goes through it
  // whoever is doing it.
  //
  // It must not flap under a live call. A refetch in flight, or one that
  // failed, keeps the presence it had; only the session ending (which removes
  // the query) or a 403 turns the phone off.
  const { data: presence } = usePresence(Boolean(user))
  const hasPhone = Boolean(presence)
  const phone = usePhoneBridgeValue(hasPhone, presence?.extensionNumber, presence?.sipDomain)

  // What a supervisor or an administrator monitors, from any page. An agent
  // may not monitor. A failure that was dismissed stays away until the next.
  const { data: monitoring } = useMonitoring(Boolean(user) && hasPhone && !hasCockpit)
  const [dismissedAt, setDismissedAt] = useState<string>()
  const isMonitoringShown =
    monitoring && !(monitoring.state === 'FAILED' && monitoring.enteredAt === dismissedAt)

  // A session that ends under an open page (it expired, it was revoked) is
  // the sign-in page's business; a blank tab tells nobody anything.
  // Only a 401 resolves the session to null; a failed fetch is not a sign-out.
  const isSessionGone = user === null
  useEffect(() => {
    if (isSessionGone) void navigate({ to: '/login', replace: true })
  }, [isSessionGone, navigate])

  if (!user) return null

  const deviceState = deviceStateOf(presence)

  return (
    <EventStreamProvider value={{ status, listeners }}>
      <PhoneBridgeProvider value={phone}>
        {/* The shell draws the trail; the page below names what it is about. */}
        <BreadcrumbDetailProvider>
          <AppShell
            user={user}
            streamStatus={status}
            pathname={pathname}
            deviceState={deviceState}
            isOnCall={presence?.availability === 'ON_CALL'}
            softphone={
              hasCockpit ? (
                <SoftphoneBar />
              ) : isMonitoringShown ? (
                <MonitoringStrip
                  monitoring={monitoring}
                  onDismiss={() => setDismissedAt(monitoring.enteredAt)}
                />
              ) : undefined
            }
          >
            <InShellProvider>
              {/* A page below would only fire requests the server is refusing. */}
              {sessionCheckFailure !== undefined ? (
                <RouteError error={sessionCheckFailure} />
              ) : (
                <Outlet />
              )}
            </InShellProvider>
          </AppShell>
        </BreadcrumbDetailProvider>
        {hasPhone && <PhoneOnboarding isBlocking={hasCockpit} />}
      </PhoneBridgeProvider>
    </EventStreamProvider>
  )
}

/**
 * The avatar's dot: whether this account's phone can be reached, for anyone
 * with a phone, and nothing for anyone without. Signed in to the queues, it
 * is the availability the queues see; signed out, it is the registration the
 * switch holds for the bound extension, which presence reports either way.
 */
function deviceStateOf(presence: Presence | null | undefined): DeviceState | undefined {
  if (!presence) return undefined
  if (presence.state === 'LOGGED_OUT') {
    return presence.isDeviceRegistered ? 'reachable' : 'unreachable'
  }
  return presence.availability === 'DEVICE_UNREACHABLE' ? 'unreachable' : 'reachable'
}
