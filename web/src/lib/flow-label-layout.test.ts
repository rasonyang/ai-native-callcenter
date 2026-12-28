import { describe, expect, it } from 'vitest'
import { placeFlowLabels, sampleFlowRoute } from './flow-label-layout'

const horizontal = (y: number) => sampleFlowRoute({ x: 20, y }, { x: 300, y })
const vertical = (x: number) => sampleFlowRoute({ x, y: 15 }, { x, y: 150 })
const canvas = { width: 320, height: 180 }
const labelSize = { width: 64, height: 18 }

describe('placeFlowLabels', () => {
  it('keeps close parallel routes attached on opposite sides without using the gutter', () => {
    const routes = [100, 104].map((x) => ({ x, y: 90, points: vertical(x) }))
    const { labels, width } = placeFlowLabels(routes, [labelSize, labelSize], [], canvas)
    expect(width).toBe(canvas.width)
    expect(labels[0]!.x + labelSize.width / 2).toBeLessThan(100)
    expect(labels[1]!.x - labelSize.width / 2).toBeGreaterThan(104)
  })

  it('avoids a leader crossing exactly at a sampled vertex of another route', () => {
    const routes = [100, 112].map((x, i) => ({
      x, y: i ? 40 : 90, points: sampleFlowRoute({ x, y: 40 }, { x, y: 140 }),
    }))
    const card = { x: 0, y: 0, width: 94, height: canvas.height }
    const { labels } = placeFlowLabels(routes, [labelSize, labelSize], [card], canvas)
    const [start, end] = labels[0]!.leader!
    const y = start.y + (end.y - start.y) * (112 - start.x) / (end.x - start.x)
    expect(y < 40 || y > 140).toBe(true)
  })

  it('keeps a label on its route and clears an unrelated crossing', () => {
    const routes = [{ x: 160, y: 80, points: horizontal(80) }, { x: 160, y: 80, points: vertical(160) }]
    const { labels } = placeFlowLabels(routes, [labelSize, labelSize], [], canvas)
    expect(labels[0]?.y).toBe(80)
    expect(Math.abs(labels[0]!.x - 160)).toBeGreaterThan(labelSize.width / 2)
    expect(labels[1]?.x).toBe(160)
    expect(Math.abs(labels[1]!.y - 80)).toBeGreaterThan(labelSize.height / 2)
  })

  it('places labels clear of cards and of each other when routes share a label row', () => {
    const routes = [{ x: 120, y: 75, points: horizontal(75) }, { x: 120, y: 100, points: horizontal(100) }]
    const card = { x: 88, y: 61, width: 64, height: 27 }
    const { labels } = placeFlowLabels(routes, [labelSize, labelSize], [card], canvas)
    expect(labels[0]?.y).toBe(75)
    expect(Math.abs(labels[0]!.x - 120)).toBeGreaterThan(card.width)
    expect(labels[1]).toMatchObject({ x: expect.any(Number), y: 100 })
  })
})
