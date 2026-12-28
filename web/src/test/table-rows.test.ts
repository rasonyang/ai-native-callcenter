import fs from 'node:fs/promises'
import path from 'node:path'
import ts from 'typescript'
import { describe, expect, it } from 'vitest'

/**
 * Static gate: a full-width row is a DetailRow, never a hand-built
 * `<Td colSpan>`. Content in such a cell sizes the whole table (a long
 * unbroken line once pushed a History row's buttons off the right edge), and
 * the fix belongs in components/table.tsx, not in each page.
 *
 * A second check (#384): a cell that bounds its own width with `truncate` or
 * `max-w-*` on the `Td` is a hand-built truncating cell. A `max-w-*` on the cell
 * is a floor, not a bound, and `truncate` makes the whole value its min-content,
 * so the cell is a `CellText` (components/table.tsx). It looks only at the
 * `Td`'s own `className` literals; a hand-built `truncate` element inside a cell
 * is not caught, because telling it from a legitimate one (an icon label, a
 * link) takes more than syntax.
 *
 * Exceptions are keyed by file and enclosing function, never a line number, so
 * they survive edits. An exception that matches nothing fails too.
 */

const SRC = path.resolve(import.meta.dirname, '..')

const EXCEPTIONS: Record<string, string> = {
  'routes/_app.admin.bots.$flowId.tsx#ToolTable':
    'a note spanning three ordinary columns of the Tools table; not a detail row under a record',
}

const BOUND_EXCEPTIONS: Record<string, string> = {
  'routes/_app.admin.bots.$flowId.tsx#ToolTable':
    'the description of a built-in tool is fixed translated prose that wraps, not a typed value',
}

/** Keys (`file#function`) of every raw `<td colSpan>` or `<Td colSpan>` in a source. */
function findColSpanCells(file: string, source: string): string[] {
  const sf = ts.createSourceFile(file, source, ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX)
  const found: string[] = []
  const visit = (node: ts.Node) => {
    if (ts.isJsxOpeningElement(node) || ts.isJsxSelfClosingElement(node)) {
      const tag = node.tagName.getText(sf)
      const hasColSpan = node.attributes.properties.some(
        (a) => ts.isJsxAttribute(a) && a.name.getText(sf) === 'colSpan',
      )
      if ((tag === 'Td' || tag === 'td') && hasColSpan) found.push(`${file}#${enclosingName(node, sf)}`)
    }
    ts.forEachChild(node, visit)
  }
  visit(sf)
  return found
}

/** Keys of every `Td` whose own className literal holds `truncate` or a `max-w-*` token. */
function findBoundedCells(file: string, source: string): string[] {
  const sf = ts.createSourceFile(file, source, ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX)
  const found: string[] = []
  const visit = (node: ts.Node) => {
    if (ts.isJsxOpeningElement(node) || ts.isJsxSelfClosingElement(node)) {
      const tag = node.tagName.getText(sf)
      if (tag === 'Td' || tag === 'td') {
        for (const a of node.attributes.properties) {
          if (!ts.isJsxAttribute(a) || a.name.getText(sf) !== 'className' || !a.initializer) continue
          const literals: string[] = []
          const collect = (n: ts.Node) => {
            if (ts.isStringLiteralLike(n)) literals.push(n.text)
            else if (ts.isTemplateHead(n) || ts.isTemplateMiddle(n) || ts.isTemplateTail(n)) literals.push(n.text)
            ts.forEachChild(n, collect)
          }
          collect(a.initializer)
          const tokens = literals.join(' ').split(/\s+/)
          if (tokens.some((t) => t === 'truncate' || t.startsWith('max-w-'))) {
            found.push(`${file}#${enclosingName(node, sf)}`)
          }
        }
      }
    }
    ts.forEachChild(node, visit)
  }
  visit(sf)
  return found
}

function enclosingName(node: ts.Node, sf: ts.SourceFile): string {
  for (let n: ts.Node | undefined = node.parent; n; n = n.parent) {
    if (ts.isFunctionDeclaration(n) && n.name) return n.name.text
    if (ts.isVariableDeclaration(n) && n.initializer && (ts.isArrowFunction(n.initializer) || ts.isFunctionExpression(n.initializer))) {
      return n.name.getText(sf)
    }
  }
  return '<module>'
}

/** Cells that are neither registered nor allowed, as failure lines. */
function violations(cells: string[], exceptions: Record<string, string>): string[] {
  return cells.filter((key) => !(key in exceptions))
}

function staleExceptions(cells: string[], exceptions: Record<string, string>): string[] {
  return Object.keys(exceptions).filter((key) => !cells.includes(key))
}

async function sourceFiles(dir: string): Promise<string[]> {
  const out: string[] = []
  for (const entry of await fs.readdir(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name)
    if (entry.isDirectory()) {
      if (entry.name === 'generated' || entry.name === 'test') continue
      out.push(...(await sourceFiles(full)))
    } else if (entry.name.endsWith('.tsx') && !/\.test\.tsx?$/.test(entry.name)) {
      out.push(full)
    }
  }
  return out
}

describe('the source tree', () => {
  it('builds no full-width row by hand', async () => {
    const cells: string[] = []
    for (const file of await sourceFiles(SRC)) {
      const rel = path.relative(SRC, file).split(path.sep).join('/')
      if (rel === 'components/table.tsx') continue
      cells.push(...findColSpanCells(rel, await fs.readFile(file, 'utf8')))
    }
    const bad = violations(cells, EXCEPTIONS)
    expect(
      bad,
      `A <Td colSpan> outside components/table.tsx: ${bad.join(', ')}. A full-width row under a record is a <DetailRow columns={n}> ` +
        `(it keeps the content from sizing the table). A spanning note across ordinary columns is registered in EXCEPTIONS with a reason.`,
    ).toEqual([])
    const stale = staleExceptions(cells, EXCEPTIONS)
    expect(stale, `EXCEPTIONS entries that match no cell any more: ${stale.join(', ')}. Remove them.`).toEqual([])
  })
})

describe('the source tree, cell bounds', () => {
  it('bounds no cell by hand', async () => {
    const cells: string[] = []
    for (const file of await sourceFiles(SRC)) {
      const rel = path.relative(SRC, file).split(path.sep).join('/')
      if (rel === 'components/table.tsx') continue
      cells.push(...findBoundedCells(rel, await fs.readFile(file, 'utf8')))
    }
    const bad = violations(cells, BOUND_EXCEPTIONS)
    expect(
      bad,
      `A <Td> with truncate or max-w-* in its className outside components/table.tsx: ${bad.join(', ')}. ` +
        `A cell that shows a typed value is a <CellText maxWidth="max-w-*"> (it truncates without flooring the column). ` +
        `A cell that is not a typed value is registered in BOUND_EXCEPTIONS with a reason.`,
    ).toEqual([])
    const stale = staleExceptions(cells, BOUND_EXCEPTIONS)
    expect(stale, `BOUND_EXCEPTIONS entries that match no cell any more: ${stale.join(', ')}. Remove them.`).toEqual([])
  })
})
