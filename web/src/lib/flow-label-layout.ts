type Point = { x: number; y: number }
type Size = { width: number; height: number }
type Rect = Point & Size
type Segment = [Point, Point]
type Route = { points: Point[]; x: number; y: number }

const CLEARANCE = 4

/** Samples the same straight or cubic segment that the SVG draws. */
export function sampleFlowRoute(start: Point, end: Point, control?: [Point, Point]): Point[] {
  if (!control) return Array.from({ length: 33 }, (_, i) => ({
    x: start.x + (end.x - start.x) * i / 32,
    y: start.y + (end.y - start.y) * i / 32,
  }))
  const [first, second] = control
  return Array.from({ length: 65 }, (_, i) => {
    const t = i / 64
    const u = 1 - t
    return {
      x: u ** 3 * start.x + 3 * u ** 2 * t * first.x + 3 * u * t ** 2 * second.x + t ** 3 * end.x,
      y: u ** 3 * start.y + 3 * u ** 2 * t * first.y + 3 * u * t ** 2 * second.y + t ** 3 * end.y,
    }
  })
}

function overlaps(a: Rect, b: Rect) {
  return a.x < b.x + b.width && b.x < a.x + a.width && a.y < b.y + b.height && b.y < a.y + a.height
}

function touches(rect: Rect, [start, end]: Segment) {
  // For horizontal and vertical runs the bounding box is the segment itself.
  if (Math.max(start.x, end.x) < rect.x || Math.min(start.x, end.x) > rect.x + rect.width ||
      Math.max(start.y, end.y) < rect.y || Math.min(start.y, end.y) > rect.y + rect.height) return false
  if (start.x === end.x || start.y === end.y) return true

  let enter = 0
  let leave = 1
  for (const [origin, delta, low, high] of [
    [start.x, end.x - start.x, rect.x, rect.x + rect.width],
    [start.y, end.y - start.y, rect.y, rect.y + rect.height],
  ] as const) {
    const first = (low - origin) / delta
    const last = (high - origin) / delta
    enter = Math.max(enter, Math.min(first, last))
    leave = Math.min(leave, Math.max(first, last))
    if (enter > leave) return false
  }
  return true
}

const cross = (p: Point, q: Point, r: Point) => (q.x - p.x) * (r.y - p.y) - (q.y - p.y) * (r.x - p.x)

function intersects([a, b]: Segment, [c, d]: Segment) {
  // A crossing at a sampled vertex touches both adjacent segment endpoints.
  for (const axis of ['x', 'y'] as const) {
    if (Math.max(a[axis], b[axis]) < Math.min(c[axis], d[axis]) ||
        Math.max(c[axis], d[axis]) < Math.min(a[axis], b[axis])) return false
  }
  return cross(a, b, c) * cross(a, b, d) <= 0 && cross(c, d, a) * cross(c, d, b) <= 0
}

function rectAt(center: Point, size: Size, gap = 0): Rect {
  return { x: center.x - size.width / 2 - gap, y: center.y - size.height / 2 - gap,
    width: size.width + 2 * gap, height: size.height + 2 * gap }
}

// Keep every sample as a label anchor, but test each straight run only once.
function collisionSegments(points: Point[]) {
  const segments: Segment[] = []
  for (let i = 1; i < points.length; i++) {
    const a = points[i - 1]!
    const b = points[i]!
    const last = segments.at(-1)
    // A reversal is collinear too, but merging it would erase the turn.
    if (last && cross(last[0], a, b) === 0 &&
        (a.x - last[0].x) * (b.x - a.x) + (a.y - last[0].y) * (b.y - a.y) >= 0) {
      last[1] = b
    } else {
      segments.push([a, b])
    }
  }
  return segments
}

export function placeFlowLabels(routes: Route[], sizes: Size[], cards: Rect[], canvas: Size) {
  const occupied = [...cards]
  const leaders: Segment[] = []
  const strokes = routes.map(({ points }) => collisionSegments(points))
  let width = canvas.width
  let height = canvas.height
  let gutterY = 12
  // Place later sibling routes first so they can use the space between branches.
  const indices = routes.map((_, index) => routes.length - 1 - index)
  const labels = indices.map((index): Point & { leader?: Segment } => {
    const route = routes[index]!
    const size = sizes[index]
    if (!size) return { x: route.x, y: route.y }
    const otherStrokes = strokes.flatMap((segments, i) => i === index ? [] : segments)
    const clear = (rect: Rect) => !occupied.some((block) => overlaps(rect, block)) &&
      !otherStrokes.some((segment) => touches(rect, segment)) &&
      !leaders.some((segment) => touches(rect, segment))
    const inside = (rect: Rect) => rect.x >= 1 && rect.y >= 1 &&
      rect.x + rect.width <= canvas.width && rect.y + rect.height <= canvas.height

    const distance = (point: Point) => (point.x - route.x) ** 2 + (point.y - route.y) ** 2
    const anchors = route.points.slice(1, -1).toSorted((a, b) => distance(a) - distance(b))
    for (const anchor of anchors) {
      const rect = rectAt(anchor, size, CLEARANCE)
      if (inside(rect) && clear(rect)) {
        occupied.push(rectAt(anchor, size))
        return anchor
      }
    }

    // When a route has no room for an inline label, keep a short leader
    // attached to an exposed point and reserve its path for later labels.
    const exposed = (radius: number) => anchors.filter((anchor) => {
      const rect = rectAt(anchor, { width: 2 * radius, height: 2 * radius })
      // A route can run close to the canvas edge. Only the label needs
      // clearance from that edge, since its leader starts on the route.
      return inside(rectAt(anchor, { width: 2, height: 2 })) && clear(rect)
    })
    // On close parallel routes, allow the anchor dot to use its actual radius
    // before resorting to a long leader. Keep full clearance for the text.
    const preferred = exposed(1 + CLEARANCE)
    const visible = preferred.length ? preferred : exposed(2)
    let nearby: Segment | undefined
    let shortest = Infinity
    for (const gap of [8, 18, 32, 50, 74, 100]) {
      for (const anchor of visible) {
        const candidates = [
          { x: anchor.x + size.width / 2 + gap, y: anchor.y },
          { x: anchor.x - size.width / 2 - gap, y: anchor.y },
          { x: anchor.x, y: anchor.y + size.height / 2 + gap },
          { x: anchor.x, y: anchor.y - size.height / 2 - gap },
          { x: anchor.x + size.width / 2 + gap, y: anchor.y + gap },
          { x: anchor.x - size.width / 2 - gap, y: anchor.y + gap },
          { x: anchor.x + size.width / 2 + gap, y: anchor.y - gap },
          { x: anchor.x - size.width / 2 - gap, y: anchor.y - gap },
          { x: anchor.x + size.width / 2 + gap, y: anchor.y + 2 * gap },
          { x: anchor.x - size.width / 2 - gap, y: anchor.y + 2 * gap },
          { x: anchor.x + size.width / 2 + gap, y: anchor.y - 2 * gap },
          { x: anchor.x - size.width / 2 - gap, y: anchor.y - 2 * gap },
          { x: anchor.x + gap, y: anchor.y + size.height / 2 + gap },
          { x: anchor.x - gap, y: anchor.y + size.height / 2 + gap },
          { x: anchor.x + gap, y: anchor.y - size.height / 2 - gap },
          { x: anchor.x - gap, y: anchor.y - size.height / 2 - gap },
        ]
        for (const point of candidates) {
          const rect = rectAt(point, size, CLEARANCE)
          const leader: Segment = [anchor, point]
          if (!inside(rect) || !clear(rect) ||
              occupied.some((block) => touches(block, leader)) ||
              leaders.some((segment) => intersects(segment, leader))) continue
          if (otherStrokes.some((segment) => intersects(segment, leader))) {
            const length = Math.hypot(point.x - anchor.x, point.y - anchor.y)
            if (length < shortest) {
              shortest = length
              nearby = leader
            }
            continue
          }
          occupied.push(rectAt(point, size))
          leaders.push(leader)
          return { x: point.x, y: point.y, leader }
        }
      }
    }

    // Keep the full label readable even for a graph with no free space along
    // a connector. This column is outside the original routes and cards.
    const x = canvas.width + 20
    const firstY = gutterY + size.height / 2
    const preferredY = Math.max(firstY, route.y)
    const gutterCenters = [preferredY]
    for (let y = firstY; y < canvas.height - size.height / 2; y += 16) {
      gutterCenters.push(y)
    }
    gutterCenters.sort((a, b) => Math.abs(a - preferredY) - Math.abs(b - preferredY))
    let leader: Segment | undefined
    let clearOfCards: Segment | undefined
    for (const y of gutterCenters) {
      for (const anchor of visible) {
        const candidate: Segment = [anchor, { x, y }]
        if (occupied.some((block) => touches(block, candidate))) continue
        clearOfCards ??= candidate
        if (otherStrokes.some((segment) => intersects(segment, candidate)) ||
            leaders.some((segment) => intersects(segment, candidate))) continue
        leader = candidate
        break
      }
      if (leader) break
    }
    // If even a gutter leader would cross another route, prefer a short
    // crossing inside the board. Never relax clearance for the label itself.
    if (!leader && nearby) {
      occupied.push(rectAt(nearby[1], size))
      leaders.push(nearby)
      return { x: nearby[1].x, y: nearby[1].y, leader: nearby }
    }
    const anchor = visible[0] ?? anchors[0]
    leader ??= clearOfCards ?? (anchor && [anchor, { x, y: preferredY }])
    const y = leader?.[1].y ?? firstY
    gutterY = y + size.height / 2 + 8
    width = Math.max(width, x + size.width + 20)
    height = Math.max(height, gutterY + 12)
    if (leader) leaders.push(leader)
    return { x: x + size.width / 2, y, leader }
  })
  return { labels: labels.toReversed(), width, height }
}
