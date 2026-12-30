import { createFileRoute } from '@tanstack/react-router'
import { useTranslation } from 'react-i18next'
import { Fragment, type ReactNode, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { Maximize, Minimize, Minus, Play, Plus, RotateCcw } from 'lucide-react'
import { Dialog } from 'radix-ui'

import { PageHeader } from '@/components/page-header'
import { Field, Input, RecordDialog } from '@/components/record-dialog'
import { CellText, DataTable, DetailRow, TBody, THead, TableMessage, Td, Th, Tr } from '@/components/table'
import { Button } from '@/components/ui/button'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { useNameThisPage } from '@/lib/breadcrumb'
import { describeError, fieldErrorText } from '@/lib/errors'
import { placeFlowLabels, sampleFlowRoute } from '@/lib/flow-label-layout'
import {
  DEFAULT_MAX_DURATION_SEC,
  describeRule,
  flowRefusal,
  globalEntries,
  locateNodes,
  locateTransition,
  revisionLabel,
  sameSpec,
  textFor,
  textListFor,
  unreachableNodes,
  useFlow,
  useFlowMutations,
  useFlowRevision,
  type FlowRevision,
  type FlowSpec,
  type FlowTool,
  type SpecLang,
} from '@/lib/flows'
import { requireRole } from '@/lib/guards'
import { cn } from '@/lib/utils'
import { PublicationState } from '@/routes/_app.admin.bots.index'

/**
 * One flow: its draft, drawn as a graph and edited as JSON.
 *
 * The two halves are the same document. The JSON is authoritative — it is what
 * is stored and what the loader reads — and the graph is how an author sees
 * whether the phases actually join up. Clicking a phase moves the editor to
 * it rather than opening a form: there is one place a flow is changed.
 */
export const Route = createFileRoute('/_app/admin/bots/$flowId')({
  beforeLoad: ({ context }) => requireRole(context.user, 'ADMIN'),
  component: FlowDesigner,
})

function FlowDesigner() {
  const { flowId } = Route.useParams()
  const { t, i18n } = useTranslation()
  const { data, isPending, isError, error } = useFlow(flowId)
  const { save, publish, restore } = useFlowMutations(flowId)

  const [name, setName] = useState('')
  const [text, setText] = useState('')
  const [lang, setLang] = useState<SpecLang>(i18n.language.startsWith('zh') ? 'zh' : 'en')
  // A reader who switches the interface to Chinese wants the Chinese copy of
  // the persona too; the toggle above the editor is for looking at the other
  // one on purpose, and holds until the interface language moves again.
  useEffect(() => {
    setLang(i18n.language.startsWith('zh') ? 'zh' : 'en')
  }, [i18n.language])
  const [selected, setSelected] = useState<string | null>(null)
  const [selectedTransition, setSelectedTransition] = useState<Edge | null>(null)
  // Where the caret stood after the last edit made while a rule was revealed.
  const afterEdit = useRef<number | null>(null)
  const [publishing, setPublishing] = useState(false)
  const [note, setNote] = useState('')
  const [tab, setTab] = useState('designer')
  // The history row opened to show its spec, if any.
  const [opened, setOpened] = useState<string | null>(null)
  // The revision waiting on "roll back to it?", while the question is open.
  const [restoring, setRestoring] = useState<FlowRevision | null>(null)
  // The revision the draft was last copied from, until it is published or
  // saved over: what the line pointing at Publish names.
  const [restoredFrom, setRestoredFrom] = useState<string | null>(null)
  // The last document that parsed, so an in-progress edit does not blank the
  // graph beside it — a half-typed brace is not a reason to lose the picture.
  const [{ spec, source: parsedSource }, setParsed] = useState<{ spec: FlowSpec; source: string }>({ spec: {}, source: '' })
  const [parseError, setParseError] = useState<string | null>(null)
  const loaded = useRef<string | null>(null)

  // The trail ends in the flow's own name, which only exists once it is here.
  useNameThisPage(data?.flow.name)

  // The server's copy seeds the editor once. Refetches after a save must not
  // overwrite what the author has typed since.
  useEffect(() => {
    if (!data || loaded.current === flowId) return
    loaded.current = flowId
    setName(data.flow.name)
    const source = JSON.stringify(data.draftSpec, null, 2)
    setText(source)
    setParsed({ spec: data.draftSpec as FlowSpec, source })
    setSelectedTransition(null)
  }, [data, flowId])

  useEffect(() => {
    const timer = setTimeout(() => {
      if (text === '') return
      try {
        if (parsedSource !== text) {
          setParsed({ spec: JSON.parse(text) as FlowSpec, source: text })
          setSelectedTransition(null)
        }
        setParseError(null)
      } catch (e) {
        setParseError(e instanceof Error ? e.message : 'invalid JSON')
      }
    }, 250)
    return () => clearTimeout(timer)
  }, [parsedSource, text])

  const nodeRanges = useMemo(() => locateNodes(text, Object.keys(spec.nodes ?? {})), [text, spec])
  const transitionRange = useMemo(
    () => selectedTransition && parsedSource === text ? locateTransition(text, selectedTransition.path) : null,
    [selectedTransition, parsedSource, text],
  )
  const orphans = useMemo(() => unreachableNodes(spec), [spec])
  const dateFormat = useMemo(
    () =>
      new Intl.DateTimeFormat(i18n.language, {
        dateStyle: 'medium',
        timeStyle: 'short',
      }),
    [i18n.language],
  )

  if (isPending) {
    return <p className="text-xs text-muted-foreground">{t('common.loading')}</p>
  }
  if (isError || !data) {
    return <p className="text-xs text-muted-foreground">{describeError(error, t)}</p>
  }

  // Not a text comparison: the column is jsonb, so a saved draft comes back in
  // the server's key order rather than the author's, and comparing the text
  // would leave every saved flow marked unsaved — and Publish, which wants a
  // clean draft, permanently disabled.
  const isDirty = name !== data.flow.name || parseError !== null || !sameSpec(spec, data.draftSpec)

  const onSave = () => {
    if (parseError) return
    restore.reset()
    save.mutate(
      { name: name.trim() || data.flow.name, spec },
      { onSuccess: () => setRestoredFrom(null) },
    )
  }

  // Rolling back replaces the draft, so it asks first only when that loses
  // something: edits not saved yet, or a saved draft that is not what callers
  // hear. Otherwise the draft already is the live revision, which the history
  // keeps.
  const hasSomethingToLose = isDirty || data.flow.hasUnpublishedChanges

  // A rollback is the revision saved as the draft, then the ordinary publish:
  // the publish dialog opens at once with its note filled in, so one confirm
  // puts it live. Cancelling it leaves the restored draft, and the line beside
  // the name, pointing at Publish.
  const rollBack = (revision: FlowRevision) => {
    restore.mutate(
      { revisionId: revision.revisionId, name: data.flow.name },
      {
        onSuccess: ({ spec: restored }) => {
          setName(data.flow.name)
          const source = JSON.stringify(restored, null, 2)
          setText(source)
          setParsed({ spec: restored, source })
          setParseError(null)
          setSelected(null)
          setSelectedTransition(null)
          setRestoredFrom(revision.revisionId)
          setNote(t('bots.restoreNote', { id: revisionLabel(revision.revisionId) }))
          setRestoring(null)
          setTab('designer')
          publish.reset()
          setPublishing(true)
        },
      },
    )
  }

  const askToRollBack = (revision: FlowRevision) => {
    if (!hasSomethingToLose) {
      rollBack(revision)
      return
    }
    restore.reset()
    setRestoring(revision)
  }

  return (
    <>
      <PageHeader
        title={data.flow.name}
        description={`${data.flow.slug} · ${t('bots.revisions', { count: data.revisions.length })}`}
        actions={
          <>
            <PublicationState flow={data.flow} />
            <div className="flex items-center rounded-md border p-0.5">
              {(['en', 'zh'] as const).map((option) => (
                <button
                  key={option}
                  type="button"
                  onClick={() => setLang(option)}
                  className={cn(
                    'h-6 rounded-[4px] px-2 text-xs',
                    lang === option ? 'bg-primary/10 text-primary' : 'text-muted-foreground',
                  )}
                >
                  {option === 'zh' ? '中文' : 'EN'}
                </button>
              ))}
            </div>
            <Button
              size="sm"
              variant="ghost"
              disabled={!isDirty || parseError !== null || save.isPending}
              onClick={onSave}
            >
              {t('bots.saveDraft')}
            </Button>
            <Button size="sm" onClick={() => setPublishing(true)} disabled={isDirty}>
              {t('bots.publish')}
            </Button>
          </>
        }
      />

      <div className="mb-3 flex items-center gap-2">
        <label htmlFor="flow-name" className="text-xs text-muted-foreground">
          {t('bots.name')}
        </label>
        <Input
          id="flow-name"
          className="h-8 w-72"
          value={name}
          onChange={(e) => setName(e.target.value)}
        />
        {isDirty && <span className="text-xs text-muted-foreground">{t('bots.unsaved')}</span>}
        {restoredFrom && !isDirty && data.flow.hasUnpublishedChanges && (
          <span role="status" className="text-xs text-muted-foreground">
            {t('bots.restored', { id: revisionLabel(restoredFrom) })}
          </span>
        )}
      </div>

      {parseError && <Notice tone="breach">{t('bots.notJson', { message: parseError })}</Notice>}
      {save.isError && (
        <Notice tone="breach">
          <Refusal error={save.error} />
        </Notice>
      )}
      {publish.isError && (
        <Notice tone="breach">
          <Refusal error={publish.error} />
        </Notice>
      )}
      {restore.isError && (
        <Notice tone="breach">
          <p className="mb-1">
            {t('bots.restoreRefused', { id: revisionLabel(restore.variables?.revisionId ?? '') })}
          </p>
          <Refusal error={restore.error} />
        </Notice>
      )}
      {orphans.length > 0 && (
        <Notice tone="ringing">{t('bots.unreachable', { nodes: orphans.join(', ') })}</Notice>
      )}

      <Tabs value={tab} onValueChange={setTab}>
        <TabsList>
          <TabsTrigger value="designer">{t('bots.tabs.designer')}</TabsTrigger>
          <TabsTrigger value="tools">{t('bots.tabs.tools')}</TabsTrigger>
          <TabsTrigger value="persona">{t('bots.tabs.persona')}</TabsTrigger>
          <TabsTrigger value="history">{t('bots.tabs.history')}</TabsTrigger>
        </TabsList>

        <TabsContent value="designer" className="pt-3">
          <div className="grid grid-cols-[minmax(0,5fr)_minmax(0,6fr)] gap-3">
            <SpecEditor
              value={text}
              onChange={(next, caret) => {
                if (selectedTransition) afterEdit.current = caret
                setSelectedTransition(null)
                setText(next)
              }}
              highlight={selectedTransition ? transitionRange : selected ? (nodeRanges[selected] ?? null) : null}
              onCursor={(position) => {
                // The caret event that follows an edit of the revealed rule is
                // the edit's own: it must not turn the rule into its phase.
                const edited = afterEdit.current
                afterEdit.current = null
                if (edited === position) return
                // A caret inside the rule that was just revealed keeps it
                // selected: revealing a rule and then editing it is the main
                // path, and the phase around it would scroll the editor away.
                if (selectedTransition && transitionRange && position >= transitionRange[0] && position <= transitionRange[1]) {
                  return
                }
                setSelectedTransition(null)
                for (const [id, [start, end]] of Object.entries(nodeRanges)) {
                  if (position >= start && position <= end) {
                    setSelected(id)
                    return
                  }
                }
              }}
            />
            <PhaseGraph
              spec={spec}
              lang={lang}
              selected={selected}
              onSelect={(id) => {
                setSelectedTransition(null)
                setSelected(id)
              }}
              selectedTransition={selectedTransition}
              onSelectTransition={(edge) => {
                setSelectedTransition(edge)
                if (edge) setSelected(null)
              }}
              orphans={orphans}
            />
          </div>
        </TabsContent>

        <TabsContent value="tools" className="pt-3">
          <ToolTable spec={spec} lang={lang} />
        </TabsContent>

        <TabsContent value="persona" className="pt-3">
          <Persona spec={spec} lang={lang} />
        </TabsContent>

        <TabsContent value="history" className="pt-3">
          <DataTable>
            <THead>
              <Th>{t('bots.revision')}</Th>
              <Th>{t('bots.note')}</Th>
              <Th align="right">{t('bots.createdAt')}</Th>
              <Th />
            </THead>
            <TBody>
              {data.revisions.length === 0 && (
                <TableMessage colSpan={4}>{t('bots.neverPublished')}</TableMessage>
              )}
              {data.revisions.map((revision) => {
                const isOpen = opened === revision.revisionId
                return (
                  <Fragment key={revision.revisionId}>
                    <Tr>
                      <Td className="font-mono text-xs">
                        {revisionLabel(revision.revisionId)}
                        {revision.isPublished && (
                          <span className="ml-2 text-xs text-primary">{t('bots.live')}</span>
                        )}
                      </Td>
                      <Td className="text-muted-foreground">
                        <CellText maxWidth="max-w-md" wrap>
                          {revision.note || '—'}
                        </CellText>
                      </Td>
                      <Td align="right" className="tabular text-muted-foreground">
                        {dateFormat.format(new Date(revision.createdAt))}
                      </Td>
                      <Td align="right" className="whitespace-nowrap">
                        <Button
                          size="sm"
                          variant="ghost"
                          aria-expanded={isOpen}
                          onClick={() => setOpened(isOpen ? null : revision.revisionId)}
                        >
                          {isOpen ? t('bots.hide') : t('bots.view')}
                        </Button>
                        <Button
                          size="sm"
                          variant="ghost"
                          disabled={restore.isPending}
                          onClick={() => askToRollBack(revision)}
                        >
                          {t('bots.rollBack')}
                        </Button>
                      </Td>
                    </Tr>
                    {isOpen && (
                      <DetailRow columns={4}>
                        <RevisionSpec flowId={flowId} revisionId={revision.revisionId} />
                      </DetailRow>
                    )}
                  </Fragment>
                )
              })}
            </TBody>
          </DataTable>
        </TabsContent>
      </Tabs>

      <RecordDialog
        open={publishing}
        onOpenChange={(open) => !open && setPublishing(false)}
        title={t('bots.publishTitle', { name: data.flow.name })}
        submitLabel={t('bots.publish')}
        isSaving={publish.isPending}
        error={publish.isError ? <Refusal error={publish.error} /> : undefined}
        onSubmit={() =>
          publish.mutate(note.trim(), {
            onSuccess: () => {
              setPublishing(false)
              setNote('')
              setRestoredFrom(null)
            },
          })
        }
      >
        <p className="text-xs text-muted-foreground">{t('bots.publishHint')}</p>
        <Field label={t('bots.note')} error={fieldErrorText(publish.error, 'note', t)}>
          <Input value={note} onChange={(e) => setNote(e.target.value)} maxLength={200} />
        </Field>
      </RecordDialog>

      <RecordDialog
        open={restoring !== null}
        onOpenChange={(open) => {
          if (open) return
          setRestoring(null)
          restore.reset()
        }}
        title={t('bots.restoreTitle', { id: revisionLabel(restoring?.revisionId ?? '') })}
        submitLabel={t('bots.continue')}
        isSaving={restore.isPending}
        error={restore.isError ? <Refusal error={restore.error} /> : undefined}
        onSubmit={() => {
          if (restoring) rollBack(restoring)
        }}
      >
        {restoring && (
          <dl className="grid grid-cols-[max-content_minmax(0,1fr)] gap-x-3 gap-y-1 text-xs">
            <dt className="text-muted-foreground">{t('bots.revision')}</dt>
            <dd className="font-mono">{revisionLabel(restoring.revisionId)}</dd>
            <dt className="text-muted-foreground">{t('bots.createdAt')}</dt>
            <dd className="tabular">{dateFormat.format(new Date(restoring.createdAt))}</dd>
            <dt className="text-muted-foreground">{t('bots.note')}</dt>
            <dd className="break-words">{restoring.note || t('bots.noNote')}</dd>
          </dl>
        )}
        <p className="text-xs text-muted-foreground">{t('bots.restoreWarning')}</p>
      </RecordDialog>
    </>
  )
}

/**
 * Why the server refused a save or a publish: what it named, when it named
 * something, else the code's own sentence. The one rendering for the notice
 * above the editor and the publish dialog, so the two say the same thing.
 */
function Refusal({ error }: { error: unknown }) {
  const { t } = useTranslation()
  const refusal = flowRefusal(error)
  if (!refusal) return <>{describeError(error, t)}</>
  if (refusal.kind === 'CAMPAIGNS') {
    return <>{t('bots.publishBlocked', { count: refusal.count })}</>
  }
  return (
    <>
      <span className="font-medium">
        {refusal.kind === 'PROBLEMS' ? t('bots.refused') : t('bots.refusedPhases')}
      </span>
      <ul className="mt-1 list-disc pl-4">
        {refusal.items.map((item, index) => (
          // Verbatim from the server. These name phases, tools and operators
          // out of the document itself, and a translation would be a
          // paraphrase of the only precise thing we have.
          <li key={`${index}:${item}`} className="break-words font-mono text-xs">
            {item}
          </li>
        ))}
      </ul>
    </>
  )
}

/**
 * One revision's spec, read-only, drawn the way the editor draws the draft.
 * It is served as stored, so a revision today's loader refuses is still shown
 * whole: that is the one a reader needs to see in order to fix it.
 */
function RevisionSpec({ flowId, revisionId }: { flowId: string; revisionId: string }) {
  const { t } = useTranslation()
  const { data, isPending, isError, error } = useFlowRevision(flowId, revisionId)
  const html = useMemo(() => (data ? paint(JSON.stringify(data.spec, null, 2), null) : ''), [data])

  if (isPending) return <p className="text-xs text-muted-foreground">{t('common.loading')}</p>
  if (isError || !data) {
    return <p className="text-xs text-muted-foreground">{describeError(error, t)}</p>
  }
  return (
    <pre
      role="region"
      tabIndex={0}
      aria-label={t('bots.revisionSpec', { id: revisionLabel(revisionId) })}
      className="m-0 max-h-[420px] overflow-auto whitespace-pre rounded-md border bg-background p-3 font-mono text-[13px] leading-5"
      dangerouslySetInnerHTML={{ __html: html }}
    />
  )
}

function Notice({ tone, children }: { tone: 'breach' | 'ringing'; children: React.ReactNode }) {
  return (
    <div
      role="alert"
      className="mb-3 rounded-md border bg-card px-3 py-2 text-xs"
      style={{ color: `var(--state-${tone})` }}
    >
      {children}
    </div>
  )
}

// --- The editor -------------------------------------------------------------

const LINE_HEIGHT = 20

/**
 * A textarea over a highlighted copy of its own text.
 *
 * Monochrome: the design system allows one accent, so structure is carried by
 * weight rather than a syntax palette, and the accent is spent on the one
 * thing that matters here — which phase is being looked at.
 */
function SpecEditor({
  value,
  onChange,
  highlight,
  onCursor,
}: {
  value: string
  onChange: (next: string, caret: number) => void
  highlight: [number, number] | null
  onCursor: (position: number) => void
}) {
  const { t } = useTranslation()
  const area = useRef<HTMLTextAreaElement | null>(null)
  const behind = useRef<HTMLPreElement | null>(null)
  const html = useMemo(() => paint(value, highlight), [value, highlight])

  useEffect(() => {
    if (!highlight || !area.current) return
    const line = value.slice(0, highlight[0]).split('\n').length
    const top = Math.max(0, (line - 3) * LINE_HEIGHT)
    area.current.scrollTop = top
    if (behind.current) behind.current.scrollTop = top
    // Only when the selection moves; following `value` would fight the typist.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [highlight])

  const sync = () => {
    if (!area.current || !behind.current) return
    behind.current.scrollTop = area.current.scrollTop
    behind.current.scrollLeft = area.current.scrollLeft
  }

  const shared =
    'absolute inset-0 m-0 overflow-auto whitespace-pre p-3 font-mono text-[13px] leading-5'

  return (
    <div className="relative h-[620px] overflow-hidden rounded-md border bg-card">
      <pre
        ref={behind}
        aria-hidden
        className={cn(shared, 'pointer-events-none')}
        dangerouslySetInnerHTML={{ __html: html }}
      />
      <textarea
        ref={area}
        value={value}
        aria-label={t('bots.specEditor')}
        spellCheck={false}
        wrap="off"
        onChange={(e) => onChange(e.target.value, e.target.selectionStart ?? 0)}
        onScroll={sync}
        onSelect={(e) => onCursor(e.currentTarget.selectionStart ?? 0)}
        className={cn(
          shared,
          'resize-none border-0 bg-transparent text-transparent caret-foreground outline-none',
        )}
      />
    </div>
  )
}

function escapeHtml(source: string): string {
  return source.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
}

function colorize(escaped: string): string {
  return escaped.replace(
    /("(?:[^"\\]|\\.)*")(\s*:)?|\b(true|false|null)\b|-?\d+(?:\.\d+)?/g,
    (match, str?: string, colon?: string, keyword?: string) => {
      if (str) {
        return colon
          ? `<span class="font-medium">${str}</span>${colon}`
          : `<span class="text-muted-foreground">${str}</span>`
      }
      if (keyword) return `<span class="text-muted-foreground">${keyword}</span>`
      return `<span class="text-muted-foreground tabular">${match}</span>`
    },
  )
}

function paint(source: string, range: [number, number] | null): string {
  if (!range) return colorize(escapeHtml(source))
  const [start, end] = range
  return (
    colorize(escapeHtml(source.slice(0, start))) +
    '<mark class="bg-primary/10 text-inherit">' +
    colorize(escapeHtml(source.slice(start, end))) +
    '</mark>' +
    colorize(escapeHtml(source.slice(end)))
  )
}

// --- The graph --------------------------------------------------------------

const NODE_W = 208
// Room for one line beneath the instruction: the wording a phase says as
// written, where it has any. The gap to the next row still clears LABEL_H.
const NODE_H = 110
const COL_GAP = 240
const ROW_GAP = 224
const PAD = 20
const LABEL_MARGIN = 112
const LABEL_H = 18
const GLOBAL_DROP = 28
const MIN_AUTO_SCALE = 0.6
const MIN_SCALE = 0.25
const MAX_SCALE = 3
// Each zoom button press multiplies (or divides) the scale by this, so a step
// feels the same at 30% and at 250%.
const ZOOM_FACTOR = 1.2
const WHEEL_ZOOM_SPEED = 0.002
const LABEL =
  'absolute z-10 -translate-x-1/2 -translate-y-1/2 w-max max-w-[200px] cursor-pointer whitespace-normal break-words rounded-md border bg-card px-1.5 text-xs leading-4 text-muted-foreground focus-visible:z-30 focus-visible:outline-2 focus-visible:outline-ring'

type Edge = {
  /** null: a global rule, which every phase can fire. */
  from: string | null
  to: string
  label: string
  index: number
  count: number
  /** Where the rule sits in the document, for locateTransition. */
  path: (string | number)[]
}

const samePath = (a: Edge, b: Edge) => JSON.stringify(a.path) === JSON.stringify(b.path)

/**
 * The arrows the global entries add (globalEntries: the global rules, the
 * fallback and the closing target), one per entry. index and count number the
 * entries into the same target, which is how their labels are stacked.
 */
function globalEdges(
  spec: FlowSpec,
  anyPhase: string,
  fallback: string,
  closing: string,
): Edge[] {
  const entries = globalEntries(spec)
  const perTarget: Record<string, number> = {}
  for (const entry of entries) perTarget[entry.to] = (perTarget[entry.to] ?? 0) + 1
  const seen: Record<string, number> = {}
  return entries.map((entry) => {
    const index = seen[entry.to] ?? 0
    seen[entry.to] = index + 1
    const label =
      entry.kind === 'rule'
        ? `${anyPhase} · ${describeRule(entry.rule)}`
        : entry.kind === 'fallback'
          ? fallback
          : closing
    const path = entry.kind === 'rule'
      ? ['global', 'transitions', spec.global!.transitions!.indexOf(entry.rule)]
      : ['global', entry.kind === 'fallback' ? 'fallbackTarget' : 'closingTarget']
    return { from: null, to: entry.to, label, index, count: perTarget[entry.to], path }
  })
}

/** An edge as drawn: where its label sits and the SVG path of its arrow. */
type Connection = { edge: Edge; x: number; y: number; path: string; points: ReturnType<typeof sampleFlowRoute> }

/**
 * How far above its dashed arrow the index-th global label into one phase
 * sits. Stacked one label height (plus a gap) apart, so labels into the same
 * phase never share a line, however wide they are.
 */
const globalLift = (index: number) => index * (LABEL_H + 4)

/** A route around the cards, with the middle of each gap its three legs run in. */
type Detour = {
  connection: Connection
  start: { x: number; y: number }
  end: { x: number; y: number }
  left: boolean
  exit: number
  lane: number
  entry: number
}

const isReturn = (d: Detour) => d.entry < d.exit
const reach = (d: Detour) => Math.abs(d.exit - d.entry)

/**
 * Phases in the order a call reaches them, laid out downwards: the entry phase
 * on the first row, everything one transition away on the next, and so on.
 *
 * Depth runs down rather than across so every arrow points the same way and
 * its label sits in the gap between two rows. Laid out across, a straight
 * chain puts each phase level with the one before it and the labels land on
 * top of the boxes they describe.
 *
 * The last row is what only the global rules reach — where a call goes when it
 * leaves the path it was on — followed by anything nothing reaches at all.
 */
function layout(spec: FlowSpec, edges: Edge[], columnGap = COL_GAP, routingInset = 32, legRoom = 0): {
  at: Record<string, { x: number; y: number }>; connections: Connection[]; width: number; height: number
} {
  const nodes = spec.nodes ?? {}
  const rows: string[][] = []
  const placed = new Set<string>()

  let frontier = spec.initialNode && nodes[spec.initialNode] ? [spec.initialNode] : []
  frontier.forEach((id) => placed.add(id))
  while (frontier.length > 0) {
    rows.push(frontier)
    const next: string[] = []
    for (const id of frontier) {
      for (const rule of nodes[id]?.transitions ?? []) {
        if (rule.target && nodes[rule.target] && !placed.has(rule.target)) {
          placed.add(rule.target)
          next.push(rule.target)
        }
      }
    }
    frontier = next
  }

  const reachable = [...placed]
  const entries = globalEntries(spec)
  const globalTargets = [...new Set(entries.map((entry) => entry.to))].filter(
    (id) => !placed.has(id),
  )
  globalTargets.forEach((id) => placed.add(id))
  if (globalTargets.length > 0) rows.push(globalTargets)

  const rest = Object.keys(nodes).filter((id) => !placed.has(id))
  if (rest.length > 0) rows.push(rest)

  // Global labels into one phase are stacked upwards (globalLift), so every
  // gap between rows grows by the height the tallest stack adds — the phase
  // with most global entries may sit in any row.
  const perTarget: Record<string, number> = {}
  for (const entry of entries) perTarget[entry.to] = (perTarget[entry.to] ?? 0) + 1
  // While editing, the first row can contain arbitrary phases if the
  // initial node is missing. Leave room above every first-row target.
  const topInset = edges.some((edge) => rows[0]?.includes(edge.to)) ? 48 + 2 * (routingInset - 32) : 0
  const stack = globalLift(Math.max(1, ...Object.values(perTarget)) - 1)
  const rowGap = ROW_GAP + stack + 2 * (routingInset - 32) + legRoom
  const firstColumn = Math.max(PAD + LABEL_MARGIN, columnGap - NODE_W)

  const at: Record<string, { x: number; y: number }> = {}
  rows.forEach((row, rowIndex) =>
    row.forEach((id, columnIndex) => {
      at[id] = { x: firstColumn + columnIndex * columnGap, y: PAD + topInset + stack + rowIndex * rowGap }
    }),
  )
  const widest = Math.max(1, ...rows.map((row) => row.length))
  const center = (x: number) => x + NODE_W / 2
  const departure = (edge: Edge, from: { x: number; y: number }) => {
    const gap = Math.min(40, (NODE_W - 32) / Math.max(1, edge.count - 1))
    return center(from.x) + (edge.index - (edge.count - 1) / 2) * gap
  }
  const incoming = new Map<string, { edge: Edge; fromX: number | undefined }[]>()
  for (const edge of edges) {
    const from = edge.from === null ? undefined : at[edge.from]
    if (!at[edge.to] || (edge.from !== null && !from)) continue
    const arrivals = incoming.get(edge.to) ?? []
    arrivals.push({ edge, fromX: from && departure(edge, from) })
    incoming.set(edge.to, arrivals)
  }
  // A shortcut can put two phases on the same row even when one follows
  // the other. Give non-cyclic links between row peers their own depth.
  // Keep the original columns so shortcuts can use the space left behind.
  const reachableSet = new Set(reachable)
  const next = new Map(reachable.map((id) => [id, new Set<string>()]))
  for (const { from, to } of edges) {
    if (from !== null && reachableSet.has(to)) next.get(from)?.add(to)
  }
  const leadsBack = (from: string, to: string) => {
    const pending = new Set([from])
    const seen = new Set<string>()
    for (const id of pending) {
      if (id === to) return true
      for (const target of next.get(id) ?? []) {
        if (!seen.has(target)) pending.add(target)
      }
      seen.add(id)
    }
    return false
  }
  const dependencies = new Map(reachable.map((id) => [id, new Set<string>()]))
  let hasSameRow = false
  for (const [from, targets] of next) {
    for (const to of targets) {
      const fromY = at[from]!.y
      const toY = at[to]!.y
      if (fromY < toY || (fromY === toY && !leadsBack(to, from))) {
        dependencies.get(to)!.add(from)
        hasSameRow ||= fromY === toY
      }
    }
  }

  const lowered = new Map<string, number>()
  if (hasSameRow) {
    const occupied = new Set<string>()
    const pending = new Set(reachable)
    const minY = (id: string) => Math.max(at[id]!.y,
      ...Array.from(dependencies.get(id)!, (from) => at[from]!.y + rowGap))
    while (pending.size > 0) {
      // All retained links advance a row or connect acyclic peers.
      const id = Array.from(pending).filter((candidate) =>
        Array.from(dependencies.get(candidate)!).every((from) => !pending.has(from)),
      ).toSorted((a, b) => minY(a) - minY(b))[0]
      if (!id) break
      const { x, y: originalY } = at[id]!
      let y = minY(id)
      while (occupied.has(`${x}:${y}`)) y += rowGap
      occupied.add(`${x}:${y}`)
      if (y !== originalY) lowered.set(id, originalY)
      at[id] = { x, y }
      pending.delete(id)
    }

    // Keep global-only and unreachable phases below the reachable rows.
    const lastY = Math.max(...reachable.map((id) => at[id]!.y))
    const follow = [...globalTargets, ...rest]
    if (follow.length > 0) {
      const shift = Math.max(0, lastY + rowGap - at[follow[0]!]!.y)
      for (const id of follow) at[id] = { x: at[id]!.x, y: at[id]!.y + shift }
    }
  }

  const ports = new Map<Edge, number>()
  const arrivalSide = new Map<Edge, number>()
  for (const [id, arrivals] of incoming) {
    const x = center(at[id]!.x)
    // Reserve the outer ports for routes approaching from the same row
    // or below. They turn back toward the top from the side. Forward
    // arrivals use the middle in source order, then global drops, then right returns.
    const approach = ({ edge, fromX }: (typeof arrivals)[number]) => {
      if (edge.from === null || fromX === undefined) return 2
      const originalY = lowered.get(id)
      if (originalY !== undefined && at[edge.from]!.y >= originalY) {
        return fromX < x ? -1 : 3
      }
      if (at[edge.from]!.y < at[id]!.y) return 0
      return fromX < x ? -1 : 3
    }
    for (const arrival of arrivals) arrivalSide.set(arrival.edge, approach(arrival))
    // Returns nest: the one whose lane is farthest out arrives farthest in.
    // From another column that is the nearest row, from this one the farthest.
    const nesting = ({ edge, fromX }: (typeof arrivals)[number]) => {
      const from = edge.from === null ? undefined : at[edge.from]
      if (!from || fromX === undefined) return [0, 0]
      // An arrival from above on the right comes before every return there.
      if (from.y < at[id]!.y) return [approach({ edge, fromX }) === 3 ? -1e9 : 0, 0]
      const isInnerFirst = (fromX < x) === (from.x === at[id]!.x)
      return [-from.x, isInnerFirst ? from.y : -from.y]
    }
    arrivals.sort((a, b) => approach(a) - approach(b) || nesting(a)[0]! - nesting(b)[0]! ||
      nesting(a)[1]! - nesting(b)[1]! || (a.fromX ?? x) - (b.fromX ?? x))
    // Keep the two short global drops on opposite sides of a central
    // phase arrow, leaving the outside of each drop free for its label.
    if (arrivals.length === 3 && arrivals[1]!.edge.from === null &&
        arrivals[2]!.edge.from === null && approach(arrivals[0]!) === 0) {
      arrivals.unshift(arrivals.splice(1, 1)[0]!)
    }
    const gap = Math.min(arrivals.length >= 4 ? 56 : 40, (NODE_W - 32) / Math.max(1, arrivals.length - 1))
    // Anchor the whole group to the aligned departure if it fits. Keep
    // sibling departures distinct even when the target has several inputs.
    const aligned = arrivals.findIndex(({ edge }) => edge.from !== null &&
      at[edge.from]!.x === at[id]!.x && at[edge.from]!.y < at[id]!.y)
    const span = gap * (arrivals.length - 1)
    const ideal = aligned < 0 ? x - span / 2 : arrivals[aligned]!.fromX! - aligned * gap
    const first = Math.max(at[id]!.x + 16, Math.min(ideal, at[id]!.x + NODE_W - 16 - span))
    arrivals.forEach(({ edge }, i) => ports.set(edge, first + i * gap))
  }
  const halfGap = (columnGap - NODE_W) / 2
  const detours: Detour[] = []
  const connections = edges.flatMap((edge): Connection[] => {
    const to = at[edge.to]
    const tx = ports.get(edge)
    if (!to || tx === undefined) return []
    const ty = to.y - 1
    const end = { x: tx, y: ty }
    if (edge.from === null) {
      const y = ty - GLOBAL_DROP - globalLift(edge.index)
      return [{ edge, x: tx, y: y - LABEL_H / 2,
        points: sampleFlowRoute({ x: tx, y }, end), path: `M ${tx} ${y} L ${tx} ${ty}` }]
    }
    const from = at[edge.from]
    if (!from) return []
    const sx = departure(edge, from)
    const sy = from.y + NODE_H
    const start = { x: sx, y: sy }
    const offset = edge.index - (edge.count - 1) / 2
    const label = { edge, x: (sx + tx) / 2, y: (sy + to.y) / 2 + offset * (LABEL_H + 4) }

    // Use the gap beside the source column for loops and returns. Both
    // horizontal legs stay in the clear bands between rows.
    const detour = () => {
      const side = from.x === to.x ? arrivalSide.get(edge) : undefined
      const left = side === -1 || (side !== 3 && tx < center(from.x))
      const connection: Connection = { ...label, points: [], path: '' }
      detours.push({ connection, start, end, left, exit: sy + routingInset, entry: ty - routingInset,
        lane: left ? from.x - halfGap : from.x + NODE_W + halfGap })
      return [connection]
    }
    if (from.y >= to.y) return detour()

    const originalY = lowered.get(edge.to)
    if (sx !== tx && originalY !== undefined && from.y < originalY &&
        !Object.values(at).some(({ x, y }) => x === to.x && y >= originalY && y < to.y)) {
      // Shift into the original empty slot before dropping down its column,
      // so a shortcut does not cut across the phases on the intervening row.
      const join = { x: tx, y: originalY - 4 }
      const cross = join.y - sy
      const first = { x: sx + (tx - sx) * 2 / 3, y: sy + cross / 3 }
      const second = { x: tx, y: join.y - cross / 3 }
      return [{
        ...label, y: (sy + join.y) / 2 + offset * (LABEL_H + 4),
        points: [...sampleFlowRoute(start, join, [first, second]), ...sampleFlowRoute(join, end).slice(1)],
        path: `M ${sx} ${sy} C ${first.x} ${first.y}, ${second.x} ${second.y}, ${join.x} ${join.y} L ${tx} ${ty}`,
      }]
    }

    // Keep a forward connector simple whenever the lane between its endpoints
    // is open. Check the cards on intervening rows before straightening it.
    const dy = ty - sy
    const minX = Math.min(sx, tx) - 8
    const maxX = Math.max(sx, tx) + 8
    const openLane = dy > 0 && !Object.values(at).some(({ x, y }) =>
      y < ty && y + NODE_H > sy && x < maxX && x + NODE_W > minX,
    )
    if (!openLane) return detour()
    if (Math.abs(tx - sx) <= dy / 4) {
      return [{ ...label, points: sampleFlowRoute(start, end), path: `M ${sx} ${sy} L ${tx} ${ty}` }]
    }
    const first = { x: sx + (tx - sx) * 2 / 3, y: sy + dy / 3 }
    const second = { x: tx, y: ty - dy / 3 }
    return [{
      ...label,
      points: sampleFlowRoute(start, end, [first, second]),
      path: `M ${sx} ${sy} C ${first.x} ${first.y}, ${second.x} ${second.y}, ${tx} ${ty}`,
    }]
  })

  // Detours that share a gap nest: a route that reaches farther runs around
  // the shorter ones. Hand out the lanes in that order, 6px apart around the
  // middle of the gap. Vertical runs that never pass the same row share one.
  const lanes = new Map<Detour, number>()
  let laneRadius = 0
  for (const middle of new Set(detours.map((d) => d.lane))) {
    const group = detours.filter((d) => d.lane === middle).toSorted((a, b) =>
      Number(a.left) - Number(b.left) ||
      Number(a.end.x > middle) - Number(b.end.x > middle) ||
      (a.left ? reach(b) - reach(a) : reach(a) - reach(b)) || b.start.x - a.start.x)
    const slots: number[] = []
    group.forEach((d, i) => {
      const beside = group.slice(0, i).flatMap((other, j) =>
        Math.max(Math.min(d.exit, d.entry), Math.min(other.exit, other.entry)) <
        Math.min(Math.max(d.exit, d.entry), Math.max(other.exit, other.entry)) ? [slots[j]!] : [])
      slots.push(Math.max(-1, ...beside) + 1)
    })
    const radius = Math.ceil(Math.max(...slots) / 2) * 6
    laneRadius = Math.max(laneRadius, radius)
    group.forEach((d, i) => lanes.set(d, middle + slots[i]! * 6 - radius))
  }

  // Horizontal legs: those whose lane goes up lie above those whose lane goes
  // down, and in both the leg that reaches farther is the outer one.
  const exitY = new Map<Detour, number>()
  const entryY = new Map<Detour, number>()
  const legs = detours.flatMap((d) => [
    { d, y: exitY, middle: d.exit, isUp: isReturn(d), length: Math.abs(lanes.get(d)! - d.start.x) },
    { d, y: entryY, middle: d.entry, isUp: !isReturn(d), length: Math.abs(lanes.get(d)! - d.end.x) },
  ])
  let legRadius = 0
  let missingRoom = 0
  let bottom = -Infinity
  for (const middle of [...new Set(legs.map((leg) => leg.middle))].toSorted((a, b) => a - b)) {
    const group = legs.filter((leg) => leg.middle === middle).toSorted((a, b) =>
      Number(b.isUp) - Number(a.isUp) || (a.isUp ? a.length - b.length : b.length - a.length))
    const radius = Math.ceil((group.length - 1) / 2) * 6
    group.forEach(({ d, y }, i) => y.set(d, middle + i * 6 - radius))
    legRadius = Math.max(legRadius, radius)
    missingRoom = Math.max(missingRoom, bottom + 6 - (middle - radius))
    bottom = middle - radius + (group.length - 1) * 6
  }
  if (laneRadius > halfGap - 4 || legRadius > routingInset - 8 || missingRoom > 0) {
    return layout(spec, edges, Math.max(columnGap, NODE_W + 2 * (laneRadius + 4)),
      Math.max(routingInset, legRadius + 8), legRoom + missingRoom)
  }
  for (const d of detours) {
    const lane = lanes.get(d)!
    const exit = exitY.get(d)!
    const entry = entryY.get(d)!
    const bends = [d.start, { x: d.start.x, y: exit }, { x: lane, y: exit },
      { x: lane, y: entry }, { x: d.end.x, y: entry }, d.end]
    d.connection.x = lane
    d.connection.y = (exit + entry) / 2
    d.connection.points = [d.start, ...bends.slice(1).flatMap((p, i) => sampleFlowRoute(bends[i]!, p).slice(1))]
    d.connection.path = 'M ' + bends.map((p) => p.x + ' ' + p.y).join(' L ')
  }
  const lowestExit = Math.max(0, ...exitY.values())
  const rightmostLane = Math.max(0, ...lanes.values())
  return {
    at,
    connections,
    width: Math.max(rightmostLane + 4, PAD + firstColumn + (widest - 1) * columnGap + NODE_W),
    height: Math.max(lowestExit + PAD, PAD * 2 + stack + Math.max(1, rows.length) * rowGap,
      ...Object.values(at).map(({ y }) => y + NODE_H + PAD)),
  }
}

function PhaseGraph({
  spec,
  lang,
  selected,
  onSelect,
  selectedTransition,
  onSelectTransition,
  orphans,
}: {
  spec: FlowSpec
  lang: SpecLang
  selected: string | null
  onSelect: (id: string) => void
  selectedTransition: Edge | null
  onSelectTransition: (edge: Edge | null) => void
  orphans: string[]
}) {
  const { t, i18n } = useTranslation()
  const nodes = spec.nodes ?? {}
  const orphaned = new Set(orphans)

  // Every arrow the loader would follow, including the ones no phase owns:
  // the global rules, the fallback and the closing target reach their target
  // from *any* phase, so
  // they are drawn entering the target alone, dashed, rather than from one
  // node that would be a lie about where the call came from. Without them the
  // phases only the global rules reach look orphaned, which is the opposite of
  // what they are — they are the phases every path can end in.
  const edges: Edge[] = useMemo(() => [
    ...Object.entries(spec.nodes ?? {}).flatMap(([from, node]) =>
      (node.transitions ?? []).map((rule, index, all) => ({
        from,
        to: rule.target ?? '',
        label: describeRule(rule),
        index,
        count: all.length,
        path: ['nodes', from, 'transitions', index],
      })),
    ),
    ...globalEdges(spec, t('bots.anyPhase'), t('bots.fallbackTarget'), t('bots.closingTarget')),
  ], [spec, t])
  const [boxEl, setBoxEl] = useState<HTMLDivElement | null>(null)
  const [labelSizes, setLabelSizes] = useState<{ width: number; height: number }[]>([])
  const geometry = useMemo(() => layout(spec, edges), [spec, edges])
  useLayoutEffect(() => {
    if (!boxEl) return
    const buttons = Array.from(boxEl.querySelectorAll<HTMLButtonElement>('[data-flow-label]'))
    const measure = () => {
      const next = buttons.map(({ offsetWidth, offsetHeight }) => ({ width: offsetWidth, height: offsetHeight }))
      setLabelSizes((previous) => previous.length === next.length && previous.every((size, i) =>
        size.width === next[i]?.width && size.height === next[i]?.height
      ) ? previous : next)
    }
    measure()
    const observer = new ResizeObserver(measure)
    buttons.forEach((button) => observer.observe(button))
    return () => observer.disconnect()
  }, [boxEl, geometry])
  const board = useMemo(() => {
    const cards = Object.values(geometry.at).map(({ x, y }) => ({ x, y, width: NODE_W, height: NODE_H }))
    return { ...geometry, ...placeFlowLabels(geometry.connections, labelSizes, cards, geometry) }
  }, [geometry, labelSizes])

  const isSelectedEdge = (edge: Edge) => selectedTransition !== null && samePath(edge, selectedTransition)
  const selectEdge = (edge: Edge) => onSelectTransition(isSelectedEdge(edge) ? null : edge)
  const hasSelection = selectedTransition !== null || selected !== null
  const isIncoming = (edge: Edge) =>
    selectedTransition === null && selected !== null && edge.to === selected && edge.from !== selected
  const isHighlighted = (edge: Edge) =>
    selectedTransition
      ? isSelectedEdge(edge)
      : selected !== null && (edge.to === selected || edge.from === selected)
  const routeOpacity = (edge: Edge) => hasSelection && !isHighlighted(edge) ? 0.23 : undefined
  const normalArrows: ReactNode[] = []
  const highlightedArrows: ReactNode[] = []
  const halos: ReactNode[] = []
  const hitArrows: ReactNode[] = []
  board.connections.forEach(({ edge, path }, i) => {
    const incoming = isIncoming(edge)
    const highlighted = isHighlighted(edge)
    // A wide transparent stroke over the arrow: the line itself is 1px.
    hitArrows.push(
      <path
        key={i}
        d={path}
        className="cursor-pointer"
        pointerEvents="stroke"
        stroke="transparent"
        strokeWidth={12}
        vectorEffect="non-scaling-stroke"
        onClick={() => selectEdge(edge)}
      />,
    )
    if (highlighted) {
      halos.push(<path key={`halo-${i}`} d={path} stroke="var(--background)" strokeWidth={6} strokeLinejoin="round" />)
    }
    ;(highlighted ? highlightedArrows : normalArrows).push(
      <path
        key={i}
        d={path}
        stroke={incoming ? 'var(--muted-foreground)' : undefined}
        strokeWidth={incoming ? 1.6 : highlighted ? 2 : 1.2}
        opacity={routeOpacity(edge)}
        strokeLinejoin="round"
        strokeDasharray={edge.from === null ? '3 3' : undefined}
        data-flow-route={i}
        markerEnd={incoming ? 'url(#phase-arrow-incoming)' : highlighted ? 'url(#phase-arrow-selected)' : 'url(#phase-arrow)'}
      />,
    )
  })

  // The graph is laid out at one size and shrunk to fit its box, so a nine-
  // phase flow is seen whole instead of being cut at the right edge and
  // finished below the fold. Scrolling stays for a flow too wide to shrink
  // legibly.
  // The viewport lives in the dialog's portal while expanded, which Radix
  // mounts after the render that opens it: effects follow the element itself.
  const box = useRef<HTMLDivElement | null>(null)
  const attachBox = useCallback((el: HTMLDivElement | null) => {
    box.current = el
    setBoxEl(el)
  }, [])
  const closeButton = useRef<HTMLButtonElement | null>(null)
  const [expanded, setExpanded] = useState(false)
  const [fitScale, setFitScale] = useState(1)
  const [zoom, setZoom] = useState<number | null>(null)
  const scale = zoom ?? fitScale
  const viewAnchor = useRef<{ x: number; y: number; pointer?: { x: number; y: number } } | null>(null)
  const fullEntry = useRef<{ center: { x: number; y: number }; left: number; top: number; scale: number } | null>(null)
  const pan = useRef<{ pointerId: number; x: number; y: number; left: number; top: number } | null>(null)
  const dragged = useRef(false)
  // The scale the next zoom step starts from. It is written by `changeZoom`
  // itself, so wheel events that arrive faster than React renders accumulate
  // instead of each starting from the last rendered scale.
  const liveScale = useRef(scale)
  // The scale the DOM was last drawn at: what scroll offsets are measured in.
  const drawnScale = useRef(scale)

  const fitToViewport = useCallback((el: HTMLDivElement) => {
    const width = el.clientWidth
    const height = el.clientHeight
    return Math.max(MIN_AUTO_SCALE, Math.min(1, width / board.width, height / board.height))
  }, [board.width, board.height])

  useLayoutEffect(() => {
    // Expanding the canvas reveals more of the diagram at the same scale.
    const el = box.current
    if (expanded || !el) return
    const fit = () => {
      if (el.clientWidth > 0 && el.clientHeight > 0) setFitScale(fitToViewport(el))
    }
    fit()
    const observer = new ResizeObserver(fit)
    observer.observe(el)
    return () => observer.disconnect()
  }, [boxEl, expanded, fitToViewport])

  useLayoutEffect(() => {
    liveScale.current = scale
    drawnScale.current = scale
  }, [scale])

  // Whether the graph is larger than its viewport, which is when dragging it
  // means something. Written to the element (`data-overflows`) rather than to
  // state: it only drives a cursor, and a render per resize buys nothing.
  useLayoutEffect(() => {
    const el = box.current
    if (!el) return
    const measure = () => {
      el.dataset.overflows = String(el.scrollWidth > el.clientWidth || el.scrollHeight > el.clientHeight)
    }
    measure()
    const observer = new ResizeObserver(measure)
    observer.observe(el)
    return () => observer.disconnect()
  }, [boxEl, scale, board.width, board.height])

  useLayoutEffect(() => {
    const el = box.current
    const anchor = viewAnchor.current
    if (!el || !anchor) return
    // The two views hand a position to each other through `viewAnchor`. After
    // the full-window view closes, the embedded viewport still holds the scale
    // of the last render until its own fit pass has run: keep the anchor until
    // the scale is the fitted one (or the user zoomed), then restore it once.
    if (!expanded && zoom === null && scale !== fitToViewport(el)) return
    viewAnchor.current = null
    el.scrollTo(
      anchor.x * scale - (anchor.pointer?.x ?? el.clientWidth / 2),
      anchor.y * scale - (anchor.pointer?.y ?? el.clientHeight / 2),
    )
    if (expanded && !fullEntry.current) {
      fullEntry.current = { center: anchor, left: el.scrollLeft, top: el.scrollTop, scale }
    }
  }, [boxEl, expanded, fitToViewport, scale, zoom])

  // `change` maps the live scale to the requested one, so a burst of steps
  // composes.
  const changeZoom = useCallback((change: (current: number) => number, point?: { x: number; y: number }) => {
    const el = box.current
    const nextScale = Math.min(MAX_SCALE, Math.max(MIN_SCALE, change(liveScale.current)))
    if (!el || nextScale === liveScale.current) return
    const offsetX = point?.x ?? el.clientWidth / 2
    const offsetY = point?.y ?? el.clientHeight / 2
    // Offsets are in the units of what is on screen, which a burst has not yet
    // redrawn.
    viewAnchor.current = {
      x: (el.scrollLeft + offsetX) / drawnScale.current,
      y: (el.scrollTop + offsetY) / drawnScale.current,
      pointer: point,
    }
    liveScale.current = nextScale
    setZoom(nextScale)
  }, [])

  useLayoutEffect(() => {
    const el = box.current
    if (!el) return
    const wheel = (event: WheelEvent) => {
      const mode = event.deltaMode
      // A touchpad pinch arrives as a wheel event with ctrlKey set: it zooms
      // the graph, and cancelling it keeps the browser from zooming the page.
      // In the embedded preview only that and Ctrl/Cmd + wheel zoom; a plain
      // wheel scrolls (the graph's own overflow, then the page). In the
      // full-window view there is no page behind it to scroll, so a plain
      // wheel zooms.
      const isZoomGesture = event.ctrlKey || event.metaKey
      if ((!expanded && !isZoomGesture) || event.deltaY === 0 || !event.cancelable) return
      event.preventDefault()
      const unit = mode === WheelEvent.DOM_DELTA_LINE ? 16 : mode === WheelEvent.DOM_DELTA_PAGE ? el.clientHeight : 1
      const bounds = el.getBoundingClientRect()
      changeZoom((current) => current * Math.exp(-event.deltaY * unit * WHEEL_ZOOM_SPEED), {
        x: event.clientX - bounds.left - el.clientLeft,
        y: event.clientY - bounds.top - el.clientTop,
      })
    }
    // Listen at the viewport so we can cancel its native wheel scrolling.
    el.addEventListener('wheel', wheel, { passive: false })
    return () => el.removeEventListener('wheel', wheel)
  }, [boxEl, changeZoom, expanded])

  // A two-finger touch pinch zooms the graph around the midpoint of the
  // fingers. `touch-action: pan-x pan-y` on the viewport keeps the browser from
  // page-zooming while one finger still scrolls natively.
  useLayoutEffect(() => {
    const el = box.current
    if (!el) return
    let last = 0
    const spread = (touches: TouchList) =>
      Math.hypot(touches[0].clientX - touches[1].clientX, touches[0].clientY - touches[1].clientY)
    const start = (event: TouchEvent) => {
      last = event.touches.length === 2 ? spread(event.touches) : 0
    }
    const move = (event: TouchEvent) => {
      if (event.touches.length !== 2 || last === 0) return
      const now = spread(event.touches)
      if (event.cancelable) event.preventDefault()
      if (now === 0) return
      const ratio = now / last
      last = now
      const bounds = el.getBoundingClientRect()
      changeZoom((current) => current * ratio, {
        x: (event.touches[0].clientX + event.touches[1].clientX) / 2 - bounds.left - el.clientLeft,
        y: (event.touches[0].clientY + event.touches[1].clientY) / 2 - bounds.top - el.clientTop,
      })
    }
    const end = (event: TouchEvent) => {
      last = event.touches.length === 2 ? spread(event.touches) : 0
    }
    el.addEventListener('touchstart', start, { passive: true })
    el.addEventListener('touchmove', move, { passive: false })
    el.addEventListener('touchend', end, { passive: true })
    el.addEventListener('touchcancel', end, { passive: true })
    return () => {
      el.removeEventListener('touchstart', start)
      el.removeEventListener('touchmove', move)
      el.removeEventListener('touchend', end)
      el.removeEventListener('touchcancel', end)
    }
  }, [boxEl, changeZoom])

  // Capture before closing: the dialog viewport has no size after it hides.
  const rememberCenter = () => {
    const el = box.current
    if (!el) return
    const entry = fullEntry.current
    // Clamping in the larger viewport can shift the centre even without a pan.
    if (entry && entry.left === el.scrollLeft && entry.top === el.scrollTop && entry.scale === scale) {
      viewAnchor.current = entry.center
      return
    }
    viewAnchor.current = {
      x: (el.scrollLeft + el.clientWidth / 2) / scale,
      y: (el.scrollTop + el.clientHeight / 2) / scale,
    }
  }

  const endPan = () => {
    pan.current = null
    if (box.current) delete box.current.dataset.dragging
  }

  const setPreviewOpen = (open: boolean) => {
    rememberCenter()
    if (!open) {
      fullEntry.current = null
      // A drag in progress when the window closes would otherwise resume
      // against the other viewport.
      endPan()
      dragged.current = false
    }
    setExpanded(open)
  }

  const resetView = () => {
    viewAnchor.current = null
    const el = box.current
    setZoom(expanded && el ? fitToViewport(el) : null)
    if (el) {
      el.scrollLeft = 0
      el.scrollTop = 0
    }
  }

  const viewport = (
    <div
      ref={attachBox}
      role="region"
      aria-label={t('bots.graph.label')}
      tabIndex={0}
      className={cn(
        'min-h-0 min-w-0 flex-1 touch-pan-x touch-pan-y overflow-auto outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring',
        'data-[overflows=true]:cursor-grab data-[overflows=true]:active:cursor-grabbing',
        // Text is selectable (a phase id can be copied) until a drag starts.
        'data-[dragging=true]:select-none',
      )}
      onPointerDown={(event) => {
        if (event.pointerType !== 'mouse' || event.button !== 0) return
        dragged.current = false
        const el = event.currentTarget
        pan.current = { pointerId: event.pointerId, x: event.clientX, y: event.clientY, left: el.scrollLeft, top: el.scrollTop }
      }}
      onPointerMove={(event) => {
        const start = pan.current
        if (!start || event.pointerId !== start.pointerId) return
        const dx = event.clientX - start.x
        const dy = event.clientY - start.y
        const el = event.currentTarget
        if (!dragged.current) {
          if (Math.hypot(dx, dy) < 4) return
          el.setPointerCapture(event.pointerId)
          dragged.current = true
          el.dataset.dragging = 'true'
          window.getSelection()?.removeAllRanges()
        }
        el.scrollLeft = start.left - dx
        el.scrollTop = start.top - dy
      }}
      onPointerUp={endPan}
      onPointerCancel={endPan}
      onLostPointerCapture={endPan}
      onPointerLeave={(event) => {
        if (!event.currentTarget.hasPointerCapture(event.pointerId)) endPan()
      }}
      onClickCapture={(event) => {
        if (dragged.current && event.detail > 0) event.stopPropagation()
        dragged.current = false
      }}
    >
      {/* Scale the painted board without reflowing its text. The wrapper
          reserves the scaled size for scrolling and clips the unscaled box. */}
      <div className="overflow-clip" style={{ width: board.width * scale, height: board.height * scale }}>
        <div className="relative origin-top-left" style={{ width: board.width, height: board.height, transform: `scale(${scale})` }}>
          <svg aria-hidden="true" className="pointer-events-none absolute inset-0" width={board.width} height={board.height} fill="none" stroke="var(--muted-foreground)">
            <defs>
              <marker
                id="phase-arrow"
                viewBox="0 0 8 8"
                refX="7"
                refY="4"
                markerWidth="7"
                markerHeight="7"
                orient="auto-start-reverse"
              >
                <path d="M 0 0 L 8 4 L 0 8 z" fill="var(--muted-foreground)" stroke="none" />
              </marker>
            </defs>
            {normalArrows}
            {board.labels.map(({ leader }, i) => leader && (
              <g key={i} data-label-leader={i} opacity={routeOpacity(board.connections[i]!.edge)} color={isSelectedEdge(board.connections[i]!.edge) ? 'var(--primary)' : 'var(--muted-foreground)'} stroke="currentColor" strokeDasharray="2 3">
                <line x1={leader[0].x} y1={leader[0].y} x2={leader[1].x} y2={leader[1].y} />
                <circle cx={leader[0].x} cy={leader[0].y} r={2} fill="currentColor" stroke="none" />
              </g>
            ))}
            {hitArrows}
          </svg>
          {/* The emphasised arrows sit above the base ones and under the phase
              boxes (later in the DOM, unstacked), so none runs through a title.
              All halos are painted first so a highlighted path stays visible
              where two cross. */}
          {highlightedArrows.length > 0 && (
            <svg aria-hidden="true" className="pointer-events-none absolute inset-0" width={board.width} height={board.height} fill="none" stroke="var(--primary)">
              <defs>
                {[
                  ['phase-arrow-selected', 'var(--primary)'],
                  ['phase-arrow-incoming', 'var(--muted-foreground)'],
                ].map(([id, color]) => (
                  <marker key={id} id={id} viewBox="0 0 8 8" refX="7" refY="4" markerWidth="5" markerHeight="5" orient="auto-start-reverse">
                    <path d="M 0 0 L 8 4 L 0 8 z" fill={color} stroke="none" />
                  </marker>
                ))}
              </defs>
              {halos}
              {highlightedArrows}
            </svg>
          )}

          {Object.entries(nodes).map(([id, node]) => {
            const position = board.at[id]
            if (!position) return null
            return (
              <button
                key={id}
                type="button"
                data-flow-phase={id}
                onClick={() => onSelect(id)}
                className={cn(
                  'absolute overflow-hidden rounded-md border bg-card p-2.5 text-left',
                  node.isTerminal && 'border-foreground/40',
                  orphaned.has(id) && 'border-dashed',
                  selected === id && selectedTransition === null && 'border-primary',
                )}
                style={{
                  left: position.x,
                  top: position.y,
                  width: NODE_W,
                  height: NODE_H,
                }}
              >
                <span className="flex items-center gap-1.5">
                  {id === spec.initialNode && (
                    <Play className="size-3 shrink-0 text-muted-foreground" />
                  )}
                  <span className="select-text truncate font-mono text-[13px] font-medium">{id}</span>
                  {node.isTerminal && (
                    <span
                      className="ml-auto shrink-0 text-xs text-muted-foreground"
                      title={t('bots.terminal')}
                    >
                      ■
                    </span>
                  )}
                </span>
                <span className="mt-1 line-clamp-2 text-xs text-muted-foreground">
                  {textFor(node.instruction, lang)}
                </span>
                {textFor(node.announce, lang) && (
                  // What the phase says as written, kept apart from the
                  // instruction because the two are read differently: one is a
                  // brief, the other is the sentence the caller hears.
                  <span
                    className="mt-1 line-clamp-1 text-xs text-muted-foreground"
                    title={textFor(node.announce, lang)}
                  >
                    <span className="font-medium">{t('bots.announce')}</span>{' '}
                    {textFor(node.announce, lang)}
                  </span>
                )}
                <span className="mt-1 flex flex-wrap gap-1">
                  {(node.tools ?? []).map((tool) => (
                    <span
                      key={tool}
                      className="rounded-md border px-1 font-mono text-xs leading-4 text-muted-foreground"
                    >
                      {tool}
                    </span>
                  ))}
                </span>
              </button>
            )
          })}

          {/* After the phases, so Tab reaches the phases first (main's order);
              stacked over them by z-index. */}
          {board.connections.map(({ edge, x, y }, i) => {
            const position = board.labels[i] ?? { x, y }
            const isSelected = isSelectedEdge(edge)
            return (
              <button
                key={`label-${i}`}
                type="button"
                data-flow-label={i}
                aria-pressed={isSelected}
                onClick={() => selectEdge(edge)}
                className={cn(
                  LABEL,
                  edge.from === null && 'border-dashed',
                  // Only the border and the arrow fade: the words stay readable.
                  hasSelection && !isHighlighted(edge) && 'border-border/40 hover:border-border focus-visible:border-border',
                  isSelected && 'z-20 border-primary text-foreground',
                )}
                style={{ left: position.x, top: position.y }}
              >
                {edge.label}
              </button>
            )
          })}
        </div>
      </div>
    </div>
  )

  const controlBar = 'flex shrink-0 flex-wrap items-center justify-end gap-1 border-b px-2 py-1'
  const controls = (
    <>
      <Button type="button" variant="ghost" size="icon-sm" aria-label={t('bots.graph.zoomOut')} title={t('bots.graph.zoomOut')} disabled={scale <= MIN_SCALE} onClick={() => changeZoom((current) => current / ZOOM_FACTOR)}>
        <Minus />
      </Button>
      <span className="min-w-11 text-center text-xs tabular text-muted-foreground">
        {new Intl.NumberFormat(i18n.language, { style: 'percent' }).format(scale)}
      </span>
      <Button type="button" variant="ghost" size="icon-sm" aria-label={t('bots.graph.zoomIn')} title={t('bots.graph.zoomIn')} disabled={scale >= MAX_SCALE} onClick={() => changeZoom((current) => current * ZOOM_FACTOR)}>
        <Plus />
      </Button>
      <Button type="button" variant="ghost" size="icon-sm" aria-label={t('bots.graph.reset')} title={t('bots.graph.reset')} onClick={resetView}>
        <RotateCcw />
      </Button>
    </>
  )

  return (
    <Dialog.Root open={expanded} onOpenChange={setPreviewOpen}>
      <div className="min-w-0">
        <div className="flex h-[620px] min-w-0 flex-col overflow-hidden rounded-md border bg-background">
          <div className={controlBar}>
            {controls}
            <Dialog.Trigger asChild>
              <Button
                type="button"
                variant="ghost"
                size="icon-sm"
                className="ml-1"
                aria-label={t('bots.graph.fullScreen')}
                title={t('bots.graph.fullScreen')}
              >
                <Maximize />
              </Button>
            </Dialog.Trigger>
          </div>
          {!expanded && viewport}
        </div>
        <Dialog.Portal>
          <Dialog.Content
            aria-describedby={undefined}
            // Focus the close button on purpose: the first tabbable element
            // would be a zoom control.
            onOpenAutoFocus={(event) => {
              event.preventDefault()
              closeButton.current?.focus()
            }}
            className="fixed inset-0 z-50 flex flex-col bg-background text-foreground outline-none"
          >
            <Dialog.Title className="sr-only">{t('bots.graph.label')}</Dialog.Title>
            <div className={controlBar}>
              {controls}
              <Dialog.Close asChild>
                <Button
                  ref={closeButton}
                  type="button"
                  variant="ghost"
                  size="icon-sm"
                  className="ml-1"
                  aria-label={t('bots.graph.exitFullScreen')}
                  title={t('bots.graph.exitFullScreen')}
                >
                  <Minimize />
                </Button>
              </Dialog.Close>
            </div>
            {viewport}
          </Dialog.Content>
        </Dialog.Portal>
      </div>
    </Dialog.Root>
  )
}

// --- The other tabs ---------------------------------------------------------

/**
 * The tools every flow has without declaring them, implemented by the platform
 * rather than by an HTTP call — listed so a reader sees the whole vocabulary
 * the model can use, not just the part this flow added.
 */
const BUILTIN_TOOLS = ['transfer_to_agent', 'take_message', 'hangup'] as const

function ToolTable({ spec, lang }: { spec: FlowSpec; lang: SpecLang }) {
  const { t } = useTranslation()
  const tools = Object.entries(spec.tools ?? {})

  return (
    <DataTable>
      <THead>
        <Th>{t('bots.tool')}</Th>
        <Th>{t('bots.description')}</Th>
        <Th>{t('bots.httpPath')}</Th>
        <Th>{t('bots.parameters')}</Th>
        <Th>{t('bots.resultSlots')}</Th>
      </THead>
      <TBody>
        {BUILTIN_TOOLS.map((toolName) => (
          <Tr key={toolName} className="h-auto">
            <Td className="py-2 align-top font-mono text-xs font-medium">{toolName}</Td>
            <Td className="max-w-72 py-2 align-top text-muted-foreground">
              {t(`bots.builtin.${toolName}`)}
            </Td>
            <Td className="py-2 align-top text-xs text-muted-foreground" colSpan={3}>
              {t('bots.builtinTool')}
            </Td>
          </Tr>
        ))}
        {tools.map(([toolName, tool]) => (
          <Tr key={toolName} className="h-auto">
            <Td className="py-2 align-top font-mono text-xs font-medium">
              <CellText maxWidth="max-w-40" wrap>
                {toolName}
              </CellText>
            </Td>
            <Td className="py-2 align-top text-muted-foreground">
              <CellText maxWidth="max-w-72" wrap>
                {textFor(tool.description, lang)}
              </CellText>
            </Td>
            <Td className="py-2 align-top font-mono text-xs">
              <CellText maxWidth="max-w-56" wrap>
                {tool.kind === 'slot'
                  ? t('bots.slotTool', { slot: tool.slot ?? '—' })
                  : `${tool.http?.method ?? 'POST'} ${tool.http?.path ?? '—'}`}
              </CellText>
            </Td>
            <Td className="py-2 align-top text-xs text-muted-foreground">
              <CellText maxWidth="max-w-64" wrap>
                <Parameters tool={tool} />
              </CellText>
            </Td>
            <Td className="py-2 align-top font-mono text-xs text-muted-foreground">
              <CellText maxWidth="max-w-56" wrap>
                {Object.entries(tool.http?.result ?? {})
                  .map(([slot, path]) => `${slot} ← ${path}`)
                  .join('; ') || '—'}
              </CellText>
            </Td>
          </Tr>
        ))}
      </TBody>
    </DataTable>
  )
}

/**
 * The tool's arguments as the schema states them — name, type, whether the
 * model must supply it, what it means, which values it may take.
 */
function Parameters({ tool }: { tool: FlowTool }) {
  const { t } = useTranslation()
  if (tool.kind === 'slot') {
    return (
      <span className="flex flex-wrap gap-x-1">
        <span className="font-mono text-foreground">value</span>
        <span className="font-mono">string</span>
        {tool.enum && tool.enum.length > 0 && (
          <span className="font-mono">{tool.enum.join(' | ')}</span>
        )}
      </span>
    )
  }
  const properties = Object.entries(tool.parameters?.properties ?? {})
  if (properties.length === 0) return <>—</>
  const required = new Set(tool.parameters?.required ?? [])
  return (
    <ul className="grid gap-1">
      {properties.map(([name, p]) => (
        <li key={name} className="flex flex-wrap gap-x-1">
          <span className="font-mono text-foreground">{name}</span>
          {p.type && <span className="font-mono">{p.type}</span>}
          {required.has(name) && (
            <span className="text-primary" title={t('bots.required')}>
              *
            </span>
          )}
          {p.enum && p.enum.length > 0 && (
            <span className="font-mono">{p.enum.map(String).join(' | ')}</span>
          )}
          {p.description && <span className="basis-full">{p.description}</span>}
        </li>
      ))}
    </ul>
  )
}

function Persona({ spec, lang }: { spec: FlowSpec; lang: SpecLang }) {
  const { t } = useTranslation()
  const rules = textListFor(spec.global?.rules, lang)

  return (
    <div className="grid max-w-3xl gap-4">
      <section className="rounded-md border bg-card p-4">
        <h2 className="text-xs font-medium uppercase tracking-wide text-muted-foreground">
          {t('bots.persona')}
        </h2>
        <p className="mt-1.5 text-sm wrap-anywhere">{textFor(spec.global?.persona, lang) || '—'}</p>
      </section>

      <section className="rounded-md border bg-card p-4">
        <h2 className="text-xs font-medium uppercase tracking-wide text-muted-foreground">
          {t('bots.rules')}
        </h2>
        <ul className="mt-1.5 list-disc pl-4">
          {rules.map((rule) => (
            <li key={rule} className="text-sm text-muted-foreground wrap-anywhere">
              {rule}
            </li>
          ))}
          {rules.length === 0 && <li className="text-sm text-muted-foreground">—</li>}
        </ul>
      </section>

      <section className="rounded-md border bg-card p-4">
        <h2 className="text-xs font-medium uppercase tracking-wide text-muted-foreground">
          {t('bots.runtime')}
        </h2>
        <dl className="mt-1.5 grid grid-cols-2 gap-x-4 gap-y-2 text-sm">
          {/* The voice is published with the persona rather than set per
              deployment: it is part of the bot's character. Empty means the
              provider's own default answers. */}
          <Fact label={t('bots.voice')}>{spec.global?.voice || t('bots.providerDefault')}</Fact>
          <Fact label={t('bots.temperature')}>
            {spec.global?.temperature == null ? (
              t('bots.providerDefault')
            ) : (
              <span className="tabular">{spec.global.temperature}</span>
            )}
          </Fact>
          <Fact label={t('bots.maxTurns')}>
            <span className="tabular">{spec.global?.maxTurns ?? '—'}</span>
          </Fact>
          <Fact label={t('bots.fallbackTarget')}>
            <span className="font-mono text-xs">{spec.global?.fallbackTarget || '—'}</span>
          </Fact>
          <Fact label={t('bots.closingTarget')}>
            <span className="font-mono text-xs">{spec.global?.closingTarget || '—'}</span>
          </Fact>
          <Fact label={t('bots.maxTurnsWithoutTool')}>
            <span className="tabular">{spec.global?.maxTurnsWithoutTool || t('bots.off')}</span>
          </Fact>
          <Fact label={t('bots.maxDurationSec')}>
            <span className="tabular">
              {spec.global?.maxDurationSec === 0
                ? t('bots.maxDurationAtCap')
                : (spec.global?.maxDurationSec ?? DEFAULT_MAX_DURATION_SEC)}
            </span>
          </Fact>
          <Fact label={t('bots.isCallerFirst')}>
            {spec.global?.isCallerFirst ? t('bots.on') : t('bots.off')}
          </Fact>
          {spec.global?.isCallerFirst ? (
            <Fact label={t('bots.callerFirstWaitMs')}>
              <span className="tabular">
                {spec.global.callerFirstWaitMs == null
                  ? t('bots.callerFirstWaitDefault', { ms: 2000 })
                  : t('bots.callerFirstWaitValue', { ms: spec.global.callerFirstWaitMs })}
              </span>
            </Fact>
          ) : null}
          <Fact label={t('bots.isOfferInOpening')}>
            {spec.global?.isOfferInOpening ? t('bots.on') : t('bots.off')}
          </Fact>
          <Fact label={t('bots.onStart')}>
            <span className="font-mono text-xs">{spec.global?.onStart || '—'}</span>
          </Fact>
          <Fact label={t('bots.alwaysAllowed')}>
            <span className="font-mono text-xs">
              {(spec.global?.alwaysAllowedTools ?? []).join(', ') || '—'}
            </span>
          </Fact>
        </dl>
      </section>
    </div>
  )
}

function Fact({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="min-w-0">
      <dt className="text-xs text-muted-foreground wrap-anywhere">{label}</dt>
      <dd className="mt-0.5 wrap-anywhere">{children}</dd>
    </div>
  )
}
