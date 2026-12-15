// SPDX-License-Identifier: Apache-2.0
//
// Emits the query parameters whose values the generated binding does not hold
// to the contract, as lookup tables the running server enforces:
//
//   internal/api/queryparams.gen.go
//
// Run through scripts/api-generate.sh, never directly.
//
// The generated wrapper binds an enum parameter as a plain string and a
// `format: date-time` parameter with a parser that also takes a bare date, as
// UTC midnight. So `status=ANSWERD` reached a store and came back as an empty
// page (#845), and `from=2026-12-01` silently moved the window by the
// deployment's offset (#720). Each table states what the contract allows, once,
// and one middleware refuses the rest.
import { readFileSync, writeFileSync } from 'node:fs'

const CONTRACT = 'docs/openapi.json'
const GO_OUT = 'internal/api/queryparams.gen.go'

const METHODS = ['get', 'put', 'post', 'delete', 'options', 'head', 'patch', 'trace']

const spec = JSON.parse(readFileSync(CONTRACT, 'utf8'))

// resolveRef follows a parameter's or a schema's $ref to what it names
// (undefined when it names nothing).
function resolveRef(obj) {
  let o = obj
  for (let i = 0; o && o.$ref; i++) {
    if (i >= 16) throw new Error(`${CONTRACT}: $ref cycle at ${o.$ref}`)
    const m = /^#\/components\/(parameters|schemas)\/(.+)$/.exec(o.$ref)
    if (!m) throw new Error(`${CONTRACT}: unsupported $ref ${o.$ref}`)
    o = spec.components?.[m[1]]?.[m[2]]
  }
  return o
}

// An operation's query parameters: the path item's own, then the operation's,
// which replace a path-level one of the same name and location.
function queryParameters(item, op, where) {
  const byKey = new Map()
  for (const raw of [...(item.parameters ?? []), ...(op.parameters ?? [])]) {
    const p = resolveRef(raw)
    if (!p) throw new Error(`${CONTRACT}: ${where} has a parameter whose $ref does not resolve`)
    byKey.set(`${p.in} ${p.name}`, p)
  }
  return [...byKey.values()].filter((p) => p.in === 'query' && p.name)
}

// enumValues validates a string enum schema and returns its values.
function enumValues(where, name, raw) {
  if (!Array.isArray(raw) || raw.length === 0) {
    throw new Error(`${CONTRACT}: ${where} parameter "${name}" has an enum that is not a non-empty list`)
  }
  for (const v of raw) {
    if (typeof v !== 'string') {
      throw new Error(`${CONTRACT}: ${where} parameter "${name}" enum value ${JSON.stringify(v)} is not a string — only string enums are enforced`)
    }
  }
  return raw
}

const enumRows = []
const enumArrayRows = []
const dateTimeRows = []
for (const [path, item] of Object.entries(spec.paths ?? {})) {
  for (const method of METHODS) {
    const op = item[method]
    if (!op) continue
    const where = `${method.toUpperCase()} ${path}`
    const enums = []
    const enumArrays = []
    const dateTimes = []
    for (const p of queryParameters(item, op, where)) {
      const schema = resolveRef(p.schema) ?? {}
      if (schema.type === 'array') {
        const items = resolveRef(schema.items) ?? {}
        if (items.format === 'date-time') {
          throw new Error(`${CONTRACT}: ${where} parameter "${p.name}" is an array of date-time values — enforceQueryParams checks one value per parameter; teach it and scripts/gen-queryparams.mjs to check each value before declaring one`)
        }
        if (items.enum !== undefined) {
          if (items.type !== undefined && items.type !== 'string') {
            throw new Error(`${CONTRACT}: ${where} parameter "${p.name}" has an array of enums of type ${items.type} — only string enums are enforced`)
          }
          enumArrays.push({ name: p.name, values: enumValues(where, p.name, items.enum) })
        }
        continue
      }
      if (schema.enum !== undefined) {
        if (schema.type !== undefined && schema.type !== 'string') {
          throw new Error(`${CONTRACT}: ${where} parameter "${p.name}" is an enum of type ${schema.type} — only string enums are enforced`)
        }
        enums.push({ name: p.name, values: enumValues(where, p.name, schema.enum) })
      }
      if (schema.format === 'date-time') {
        if (schema.type !== 'string') {
          throw new Error(`${CONTRACT}: ${where} parameter "${p.name}" has format date-time on type ${schema.type} — only a string is read as a date-time`)
        }
        dateTimes.push(p.name)
      }
    }
    if (enums.length) enumRows.push({ key: where, params: enums.sort((a, b) => (a.name < b.name ? -1 : 1)) })
    if (enumArrays.length) enumArrayRows.push({ key: where, params: enumArrays.sort((a, b) => (a.name < b.name ? -1 : 1)) })
    if (dateTimes.length) dateTimeRows.push({ key: where, names: dateTimes.sort() })
  }
}
if (enumRows.length === 0) throw new Error(`${CONTRACT}: no enum query parameters found`)
if (dateTimeRows.length === 0) throw new Error(`${CONTRACT}: no date-time query parameters found`)
const byKey = (a, b) => (a.key < b.key ? -1 : a.key > b.key ? 1 : 0)
enumRows.sort(byKey)
enumArrayRows.sort(byKey)
dateTimeRows.sort(byKey)

const q = (s) => JSON.stringify(s)

const go = `// SPDX-License-Identifier: Apache-2.0

// Code generated from ${CONTRACT} (enum and date-time query parameters) by scripts/gen-queryparams.mjs. DO NOT EDIT.

package api

// QueryEnumsByRoute is every query parameter whose schema is an enum, keyed
// "METHOD /path" then parameter name — the same route key
// OperationSecurityByRoute uses — with its allowed values in contract order.
// The generated binding reads such a parameter as any string; a value not
// listed here is not one the operation takes.
var QueryEnumsByRoute = map[string]map[string][]string{
${enumRows.map((r) => `\t${q(r.key)}: {
${r.params.map((p) => `\t\t${q(p.name)}: {${p.values.map(q).join(', ')}},`).join('\n')}
\t},`).join('\n')}
}

// QueryEnumArraysByRoute is every query parameter whose schema is an array of
// an enum, keyed "METHOD /path" then parameter name — the same route key
// OperationSecurityByRoute uses — with the allowed values of its items in
// contract order. The parameter may be repeated once per value; every value
// not listed here is not one the operation takes.
var QueryEnumArraysByRoute = map[string]map[string][]string{
${enumArrayRows.map((r) => `\t${q(r.key)}: {
${r.params.map((p) => `\t\t${q(p.name)}: {${p.values.map(q).join(', ')}},`).join('\n')}
\t},`).join('\n')}
}

// QueryDateTimesByRoute is every query parameter declared ${'`'}format: date-time${'`'},
// keyed "METHOD /path", names sorted. The generated binding also accepts a
// bare date there and reads it as UTC midnight; the contract does not.
var QueryDateTimesByRoute = map[string][]string{
${dateTimeRows.map((r) => `\t${q(r.key)}: {${r.names.map(q).join(', ')}},`).join('\n')}
}
`

writeFileSync(GO_OUT, go)
process.stderr.write(`gen-queryparams: ${enumRows.length} operations with enums, ${enumArrayRows.length} with enum arrays, ${dateTimeRows.length} with date-times -> ${GO_OUT}\n`)
