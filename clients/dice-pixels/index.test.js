import { test } from 'node:test'
import assert from 'node:assert/strict'
import { createPixels, sidesOf } from './index.js'

class FakePixel {
  constructor (id, dieType = 'd20') { Object.assign(this, { pixelId: id, dieType, batteryLevel: 70, name: 'Red', l: {} }) }
  addEventListener (e, f) { (this.l[e] ||= new Set()).add(f) }
  removeEventListener (e, f) { this.l[e]?.delete(f) }
  emit (e, v) { for (const f of this.l[e] || []) f(v) }
  count (e) { return this.l[e]?.size || 0 }
  async disconnect () { this.closed = true }
}

function setup (pixel, connect = async () => {}) {
  const rolls = []; const statuses = []; let connects = 0
  const p = createPixels({
    onRoll: r => rolls.push(r),
    onStatus: s => statuses.push(s),
    lib: { requestPixel: async () => pixel, repeatConnect: async (...a) => { connects++; return connect(...a) } }
  })
  return { p, rolls, statuses, connects: () => connects }
}

test('sidesOf', () => {
  assert.deepEqual(['d4', 'd6', 'd6pipped', 'd8', 'd10', 'd12', 'd20', 'd00', 'd6fudge', 'unknown'].map(sidesOf),
    [4, 6, 6, 8, 10, 12, 20, null, null, null])
})

test('a paired die emits its faces with id, sides and battery 0..1', async () => {
  const px = new FakePixel(1805428990)
  const { p, rolls } = setup(px)
  assert.deepEqual(await p.pair(), { pixel_id: '1805428990', sides: 20, die_type: 'd20', name: 'Red' })
  px.emit('roll', 17)
  assert.deepEqual(rolls, [{ pixel_id: '1805428990', sides: 20, face: 17, battery: 0.7, die_type: 'd20' }])
})

test('a dropped die is reconnected until forgotten', async () => {
  const px = new FakePixel(7)
  const { p, statuses, connects } = setup(px)
  await p.pair()
  px.emit('statusChanged', { status: 'disconnected' })
  assert.equal(connects(), 2)
  await p.forget('7')
  assert.equal(px.closed, true)
  assert.equal(px.count('roll') + px.count('statusChanged'), 0)
  assert.deepEqual(p.list(), [])
  px.emit('statusChanged', { status: 'disconnected' })
  assert.equal(connects(), 2)
  assert.deepEqual(statuses.map(s => s.status), ['disconnected'])
})

test('a reconnect that gives up reports lost', async () => {
  const px = new FakePixel(8)
  let first = true
  const { p, statuses } = setup(px, async () => { if (!first) throw new Error('gone'); first = false })
  await p.pair()
  px.emit('statusChanged', { status: 'disconnected' })
  await new Promise(r => setImmediate(r))
  assert.deepEqual(statuses.map(s => s.status), ['disconnected', 'lost'])
})

test('re-pairing a die replaces its listeners (no double faces)', async () => {
  const px = new FakePixel(9)
  const { p, rolls } = setup(px)
  await p.pair(); await p.pair()
  px.emit('roll', 3)
  assert.equal(rolls.length, 1)
})

test('a failed connect attaches nothing', async () => {
  const px = new FakePixel(10)
  const { p } = setup(px, async () => { throw new Error('no') })
  await assert.rejects(p.pair())
  assert.equal(px.count('roll'), 0)
  assert.deepEqual(p.list(), [])
})
