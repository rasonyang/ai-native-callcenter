import { LogOut } from 'lucide-react'
import { Dialog } from 'radix-ui'
import { useEffect, useRef, type ReactNode } from 'react'
import { useTranslation } from 'react-i18next'

import { StatusDot } from '@/components/status-pill'
import { Button } from '@/components/ui/button'
import { signOutErrorText } from '@/lib/errors'
import { optionsUrl, useExtensionInstalled, usePhoneBridge, webStoreUrl } from '@/lib/phone-bridge'
import { useLogout } from '@/lib/session'

/**
 * The three things a phone's owner does once, before their first call. Anyone
 * with a phone has it, whatever their role, so the copy says nothing about the
 * queues: a supervisor's Listen, Whisper and Barge ring the same phone.
 *
 * Who it blocks is `isBlocking`, and only the agent cockpit blocks. There it
 * opens by itself and covers the screen while any step is undone, because
 * none of the rest of the cockpit works without a phone: a queue cannot offer
 * a call to a browser that cannot ring. Nothing dismisses it and there is
 * nothing to remember — the rows read the extension's own state, so each one
 * completes itself as the agent does it and the card leaves when the last one
 * does. The lost-contact card blocks the same way. Both blocking cards offer
 * Sign out, though, so an agent in a browser they do not want to set up can
 * leave instead of clearing its cookies by hand.
 *
 * Anyone else with a phone (a supervisor with an agent identity) needs it
 * for listening in and nothing else, so neither card ever opens by itself on
 * their screens: the wallboard, the queues and the ledger work without a
 * phone. The setup card opens only when they ask for it (`openOnboarding`),
 * and they can always put it away again, steps undone or not. It gives the
 * focus back to what opened it.
 *
 * It opens only on a settled reading. Before the first hello has been
 * answered, or has gone unanswered through a whole run (`UNKNOWN`), the page
 * does not know whether anything is wrong, and a wizard shown on that guess
 * told agents whose phone was fine to do two things they had already done
 * (issue #187). So `UNKNOWN` renders nothing; the card opens when the
 * extension is `ABSENT`, or `PRESENT` with the microphone not granted.
 *
 * Step 2 is the extension answering hello: a content script only runs on a
 * site its owner allowed, so an answer is the proof that this one is allowed.
 * It has three readings — done (`PRESENT`), checking (nothing settled yet,
 * only seen when the agent opened the card themselves) and pending
 * (`ABSENT`) — and offers its actions only once step 1 is done, because
 * "allow this site" means nothing for an extension that is not there.
 * Step 1 cannot share that signal, or an extension that is installed but not
 * yet allowed here would read as not installed. It ticks on a probe of the
 * extension's web-accessible options page, which needs no content script, or
 * on an answer to hello (a differently keyed build misses the probe but
 * answers once allowed). A hello run in progress leaves `PRESENT` standing,
 * so steps 1 and 2 do not flicker while the page re-verifies.
 *
 * Nothing here asks for a refresh to notice a change. An extension that
 * injects into open tabs sets its marker and the bridge says hello again;
 * the bridge also asks on focus and, while nothing answers, every few
 * seconds, so a card that came up on silence leaves by itself when the
 * content script returns. The Reload buttons are for extension builds that
 * only inject into pages loaded after the fact.
 */
export function PhoneOnboarding({
  isBlocking,
}: {
  /**
   * Setup unfinished blocks the screen: the cards open by themselves and
   * cannot be dismissed. Otherwise the setup card opens only when asked for
   * and can always be dismissed.
   */
  isBlocking: boolean
}) {
  const { t } = useTranslation()
  const { presence, state, extensionId, isOnboardingForced, closeOnboarding } = usePhoneBridge()

  // A state is only as current as the extension that sent it: once it has
  // stopped answering, its last word about the microphone is not evidence.
  const isPresent = presence === 'PRESENT'
  const isMicrophoneGranted = isPresent && state?.microphone === 'GRANTED'
  const isRequired = isBlocking && (presence === 'ABSENT' || (isPresent && !isMicrophoneGranted))
  const open = isRequired || (isBlocking && presence === 'LOST') || isOnboardingForced
  // Probed once as the bridge comes up, so a card that opens on the first
  // verdict opens with step 1 already right; after that only the open card
  // has a step 1 to keep current.
  const isInstalled = useExtensionInstalled(open)

  // Where the card can be dismissed it was asked for, and it leaves with the
  // last step done, as the blocking one does.
  const isFinished = !isBlocking && isOnboardingForced && isMicrophoneGranted
  useEffect(() => {
    if (isFinished) closeOnboarding()
  }, [isFinished, closeOnboarding])
  const opener = useRef<Element | null>(null)

  if (!open) return null

  // An extension that has answered this browser before and is not answering
  // now is installed, allowed and registered — its worker held the SIP
  // registration right through the machine being asleep. What went away is
  // the content script in this tab, and only a navigation brings it back.
  // Three undone steps here would be three lies. An agent who opened the card
  // themselves asked for the steps, and gets them.
  if (presence === 'LOST' && !isOnboardingForced) return <LostContactCard />

  return (
    <Dialog.Root open onOpenChange={(next) => !next && !isRequired && closeOnboarding()}>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-black/20" />
        <Dialog.Content
          className="fixed left-1/2 top-1/2 z-50 w-[440px] -translate-x-1/2 -translate-y-1/2 rounded-md border bg-card p-4 shadow-md"
          onEscapeKeyDown={(event) => isRequired && event.preventDefault()}
          onPointerDownOutside={(event) => isRequired && event.preventDefault()}
          onInteractOutside={(event) => isRequired && event.preventDefault()}
          onOpenAutoFocus={() => {
            opener.current = document.activeElement
          }}
          // The card has no trigger of its own to give the focus back to.
          onCloseAutoFocus={(event) => {
            if (isBlocking || !(opener.current instanceof HTMLElement)) return
            event.preventDefault()
            opener.current.focus()
          }}
        >
          <Dialog.Title className="text-base font-medium">
            {t('phone.onboarding.title')}
          </Dialog.Title>
          <Dialog.Description className="mt-1 text-xs text-muted-foreground">
            {t('phone.onboarding.subtitle')}
          </Dialog.Description>
          <ol className="mt-4 space-y-3">
            <Step
              number={1}
              status={isInstalled || isPresent ? 'done' : 'pending'}
              title={t('phone.onboarding.install.title')}
              text={t('phone.onboarding.install.text')}
            >
              <ExternalLink href={webStoreUrl()}>
                {t('phone.onboarding.install.action')}
              </ExternalLink>
              <ReloadButton>{t('phone.onboarding.install.reload')}</ReloadButton>
            </Step>
            <Step
              number={2}
              status={isPresent ? 'done' : presence === 'ABSENT' ? 'pending' : 'checking'}
              title={t('phone.onboarding.site.title')}
              text={t('phone.onboarding.site.text', { host: window.location.hostname })}
            >
              {isInstalled && (
                <>
                  <ExternalLink href={optionsUrl('site', extensionId)}>
                    {t('phone.onboarding.site.action')}
                  </ExternalLink>
                  <ReloadButton>{t('phone.onboarding.site.reload')}</ReloadButton>
                </>
              )}
            </Step>
            <Step
              number={3}
              status={isMicrophoneGranted ? 'done' : 'pending'}
              title={t('phone.onboarding.microphone.title')}
              text={t('phone.onboarding.microphone.text')}
            >
              <ExternalLink href={optionsUrl('microphone', extensionId)}>
                {t('phone.onboarding.microphone.action')}
              </ExternalLink>
            </Step>
          </ol>
          {isRequired && (
            <div className="mt-4 flex justify-end border-t pt-3">
              <SignOutButton />
            </div>
          )}
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  )
}

/**
 * The card for a phone that is there but out of reach.
 *
 * It blocks like the setup card does — a page that cannot reach the extension
 * cannot ring, answer or hang up, so there is nothing behind it to work with
 * — and it says the one true thing and offers the one action that fixes it,
 * plus Sign out for a browser its owner does not want to reload into service.
 */
function LostContactCard() {
  const { t } = useTranslation()
  const reloadButton = useRef<HTMLButtonElement>(null)
  return (
    <Dialog.Root open>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-black/20" />
        <Dialog.Content
          className="fixed left-1/2 top-1/2 z-50 w-[400px] -translate-x-1/2 -translate-y-1/2 rounded-md border bg-card p-4 shadow-md"
          onEscapeKeyDown={(event) => event.preventDefault()}
          onPointerDownOutside={(event) => event.preventDefault()}
          onInteractOutside={(event) => event.preventDefault()}
          // Reload is the card's one action; Sign out is before it in the DOM
          // for layout, so keep focus on Reload when the card opens.
          onOpenAutoFocus={(event) => {
            event.preventDefault()
            reloadButton.current?.focus()
          }}
        >
          <Dialog.Title className="text-base font-medium">{t('phone.lost.title')}</Dialog.Title>
          <Dialog.Description className="mt-1 text-xs text-muted-foreground">
            {t('phone.lost.text')}
          </Dialog.Description>
          <div className="mt-4 flex justify-end gap-2">
            <SignOutButton />
            <Button ref={reloadButton} size="sm" onClick={() => window.location.reload()}>
              {t('phone.lost.action')}
            </Button>
          </div>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  )
}

/**
 * The way out of a blocking card: an account whose phone is not set up here
 * can leave instead of clearing this browser's cookies by hand. It is the same
 * sign-out as the user menu's, so an agent is also signed out of their phone
 * in whichever browser that phone is in.
 */
function SignOutButton() {
  const { t } = useTranslation()
  const logout = useLogout()
  return (
    <div className="flex flex-col items-end gap-1">
      <Button
        type="button"
        variant="outline"
        size="sm"
        disabled={logout.isPending}
        onClick={() => logout.mutate()}
      >
        <LogOut />
        {t('common.signOut')}
      </Button>
      {logout.isError && (
        <p role="alert" className="text-xs" style={{ color: 'var(--state-breach)' }}>
          {signOutErrorText(logout.error, t)}
        </p>
      )}
    </div>
  )
}

/** One step: where it stands, what it is, and the one place to go and do it. */
function Step({
  number,
  status,
  title,
  text,
  children,
}: {
  number: number
  /** `checking` is not knowing yet: neither done nor something to go and do. */
  status: 'done' | 'pending' | 'checking'
  title: string
  text: string
  children: ReactNode
}) {
  const { t } = useTranslation()
  const isDone = status === 'done'
  return (
    <li className="flex gap-3">
      <span className="tabular mt-0.5 flex size-5 shrink-0 items-center justify-center rounded-full border text-xs text-muted-foreground">
        {number}
      </span>
      <div className="min-w-0 flex-1 space-y-1">
        <div className="flex items-center gap-1.5">
          <StatusDot color={isDone ? 'var(--state-available)' : 'var(--state-offline)'} />
          <span className={isDone ? 'text-sm text-muted-foreground' : 'text-sm font-medium'}>
            {title}
          </span>
          <span className="sr-only">
            {t(`phone.onboarding.${status}`)}
          </span>
        </div>
        <p className="text-xs text-muted-foreground">{text}</p>
        {status === 'pending' && children && (
          <div className="flex items-center gap-2 pt-0.5">{children}</div>
        )}
      </div>
    </li>
  )
}

/**
 * The fallback for an extension build that does not inject into tabs already
 * open when it was installed or a site was allowed: such a build only reaches
 * this page after it loads again.
 */
function ReloadButton({ children }: { children: ReactNode }) {
  return (
    <Button variant="outline" size="sm" onClick={() => window.location.reload()}>
      {children}
    </Button>
  )
}

/**
 * Links out of the page. `chrome-extension://` targets cannot be opened by
 * script, so these are anchors an agent clicks, never a navigation this code
 * performs.
 *
 * With no id to address there is no link to render. Chrome blocks a made-up
 * `chrome-extension://` origin outright, so the honest answer is the route
 * that always works: the options page, opened from chrome://extensions.
 */
function ExternalLink({ href, children }: { href: string | null; children: ReactNode }) {
  const { t } = useTranslation()
  if (!href) {
    return (
      <p className="text-xs text-muted-foreground">{t('phone.onboarding.noExtensionId')}</p>
    )
  }
  return (
    <Button asChild variant="outline" size="sm">
      <a href={href} target="_blank" rel="noopener noreferrer">
        {children}
      </a>
    </Button>
  )
}
