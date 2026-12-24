// Runs the page's own script against a pretend browser: node --test web/page.test.mjs
import test from 'node:test'
import assert from 'node:assert/strict'
import fs from 'node:fs'
import vm from 'node:vm'

const script = fs.readFileSync(new URL('./index.html', import.meta.url), 'utf8').match(/<script>\n([\s\S]*?)<\/script>/)[1]

// page() starts the script. answer(url) returns what the server says: {status, body, wait: a promise to wait for}.
// drawn collects the dots on the charts as {canvas, x, y, r}.
function page(answer) {
  const els = {}, drawn = [], asked = [], limits = []
  const el = id => els[id] ??= {
    id, style: {}, dataset: { h: '300' }, value: '', textContent: '', innerHTML: '', className: '', clientWidth: 350, clientHeight: 300, firstChild: { nodeValue: '–' },
    classList: { add(c) { els[id].className += ' ' + c } }, addEventListener() {}, querySelectorAll() { return this.buttons = [...this.innerHTML.matchAll(/<button[^>]*data-h="(\d+)" class="(\w*)"/g)].map(m => ({ dataset: { h: m[1] }, on: m[2] === 'on' })) }, getBoundingClientRect: () => ({ left: 0, top: 0, width: 350 }),
    getContext: () => new Proxy({}, { get: (o, k) => k === 'measureText' ? () => ({ width: 40 }) : k === 'arc' ? (x, y, r) => drawn.push({ canvas: id, x, y, r }) : o[k] ?? (() => {}) }),
  }
  const ctx = vm.createContext({
    console, Date, Math, URLSearchParams, Promise, clearTimeout() {}, setTimeout: () => 0, setInterval: () => 0, addEventListener() {}, matchMedia: () => ({ matches: false }),
    getComputedStyle: () => ({ getPropertyValue: () => '#fff' }), localStorage: { getItem: () => null, setItem() {} },
    document: { querySelector: el, documentElement: {} },
    // a time limit that only runs out when the test says so
    AbortSignal: { timeout: ms => { let end; const gone = new Promise((_, reject) => { end = () => reject(new Error('timed out')) }); gone.catch(() => {}); limits.push({ ms, end }); return { gone } } },
    fetch: async (url, o) => { asked.push(url); const a = answer(url); await Promise.race([a.wait, o?.signal?.gone ?? a.wait]); return { ok: (a.status ?? 200) < 400, status: a.status ?? 200, json: async () => { if (typeof a.body === 'string') throw new SyntaxError('not JSON'); return a.body } } },
  })
  ctx.window = ctx
  vm.runInContext(script, ctx)
  return { el, drawn, asked, limits, run: code => vm.runInContext(code, ctx), settle: () => new Promise(r => setTimeout(r, 20)) }
}

const now = Date.now() / 1000
const good = (ts, down = 265) => ({ ts, ok: 1, down, up: 280, ping: 5, flag: '', server: 's', err: '' })
const failed = ts => ({ ts, ok: 0, down: null, up: null, ping: null, flag: '', server: '', err: 'timeout' })
// data is what GET api/data answers for these tests and this range.
function data(rows, hours = 48, more = {}) {
  const inRange = rows.filter(r => r.ts >= now - hours * 3600), last = rows.at(-1) ?? null
  return { now, plan: 300, interval: 1800, retention: hours * 3600, store: 720 * 3600, running: false, next_run: now + 900, retest_at: 0, alert: '', baseline: null, maint: [], grace: 1800,
    last, last_ok: rows.findLast(r => r.ok) ?? null, stale: !!last && last.ts < now - 3 * 3600, rows: inRange, stats: {}, ok_count: inRange.filter(r => r.ok).length, total: inRange.length, ...more }
}
const list = { total: 0, rows: [] }

test('the header is about the latest tests, not about the chosen range', async () => {
  const yesterday = now - 30 * 3600
  const p = page(url => ({ body: url.startsWith('api/data') ? data([good(yesterday)], 6) : list }))
  await p.settle()
  assert.match(p.el('#state').textContent, /^No test since /)
  assert.match(p.el('#dot').className, /warn/)
  assert.match(p.el('#sPing').textContent, /test \d+ [A-Z][a-z]{2} \d\d:\d\d$/) // with its date
  assert.equal(p.el('#vDown').firstChild.nodeValue, '265')
})

test('no figures are left standing when nothing succeeded lately', async () => {
  const p = page(url => ({ body: url.startsWith('api/data') ? data([failed(now - 60)], 6) : list }))
  p.el('#vDown').firstChild.nodeValue = '265' // from an earlier answer
  await p.settle()
  assert.equal(p.el('#vDown').firstChild.nodeValue, '–')
})

test('a late answer for the previous range is ignored', async () => {
  let release
  const slow = new Promise(r => { release = r })
  const rows = [good(now - 60)]
  const p = page(url => url.includes('hours=720') ? { body: data(rows, 720), wait: slow } : { body: url.startsWith('api/data') ? data(rows, url.includes('hours=6') ? 6 : 48) : list })
  await p.settle()
  p.run('rangeH = 720; load(); rangeH = 6; load()') // 30d is tapped, then 6h before 30d has answered
  await p.settle()
  release()
  await p.settle()
  assert.equal(p.run('rangeH'), 6)
  assert.match(p.el('#ttl').textContent, /last 6 h$/)
})

test('while the monitor is down the page says so and does not ask every second', async () => {
  let down = false
  const p = page(url => down ? { status: 502, body: '<h1>down</h1>' } : { body: url.startsWith('api/data') ? data([good(now - 60)], 48, { next_run: now - 1 }) : list })
  await p.settle()
  down = true
  await p.run('load()')
  assert.equal(p.el('#state').textContent, 'Not responding')
  assert.match(p.el('#dot').className, /warn/)
  assert.equal(p.el('#off').style.display, 'block')
  const before = p.asked.length
  p.run('if (typeof lastLoad !== "undefined") lastLoad = 0; if (typeof lastTry !== "undefined") lastTry = 0; for (let i = 0; i < 5; i++) tickNext()') // five seconds later
  assert.equal(p.asked.length, before)
  assert.equal(p.el('#next').textContent, '')
  down = false
  await p.run('load()')
  assert.equal(p.el('#off').style.display, 'none')
  assert.equal(p.el('#state').textContent, 'Normal')
})

test('a late history or event list for the previous range is ignored', async () => {
  let release
  const slow = new Promise(r => { release = r })
  const rows = [good(now - 60)]
  const event = { total: 1, rows: [{ ts: now - 60, kind: 'blip', msg: 'from the 30 day list' }] }
  const test = { total: 1, rows: [{ ...good(now - 60), server: 'from the 30 day list' }] }
  const p = page(url => url.startsWith('api/data') ? { body: data(rows, url.includes('hours=6') ? 6 : 48) }
    : url.includes('hours=720') ? { body: url.startsWith('api/tests') ? test : event, wait: slow } : { body: list })
  await p.settle()
  p.run('rangeH = 720; loadTests(); loadEvents(); rangeH = 6; load()')
  await p.settle()
  release()
  await p.settle()
  assert.doesNotMatch(p.el('#rows').innerHTML, /30 day list/)
  assert.doesNotMatch(p.el('#events').innerHTML, /30 day list/)
})

test('a good result between failures shows up on both charts', async () => {
  const at = i => now - (90 - i) * 1800
  const rows = Array.from({ length: 90 }, (_, i) => [40, 41, 43, 44].includes(i) ? failed(at(i)) : good(at(i))) // 42 is on its own
  const p = page(url => ({ body: url.startsWith('api/data') ? data(rows) : list }))
  await p.settle()
  const dots = p.drawn.filter(d => d.r === 1.8)
  assert.equal(dots.filter(d => d.canvas === '#cSpeed').length, 2) // download and upload
  assert.equal(dots.filter(d => d.canvas === '#cPing').length, 1)
})

test('a request that hangs is given up on, and no other is started meanwhile', async () => {
  let hang = false
  const p = page(url => ({ wait: hang ? new Promise(() => {}) : undefined, body: url.startsWith('api/data') ? data([good(now - 60)], 48, { next_run: now - 1 }) : list }))
  await p.settle()
  assert.equal(p.limits.length, p.asked.length) // every request has a time limit
  assert.ok(p.limits.every(l => l.ms === 15000))
  hang = true
  p.run('load()')
  const before = p.asked.length
  p.run('lastTry = 0; for (let i = 0; i < 5; i++) tickNext()')
  assert.equal(p.asked.length, before)
  p.run('rangeH = 6; load()') // the viewer's choice does not wait
  assert.equal(p.asked.length, before + 1)
  p.limits.forEach(l => l.end())
  await p.settle()
  assert.equal(p.el('#state').textContent, 'Not responding')
  p.run('lastTry = 0; tickNext()')
  assert.equal(p.asked.length, before + 1) // offline: the slower retry takes over
})

test('the chosen range is marked at once, also while the monitor is down', async () => {
  let down = false
  const p = page(url => down ? { status: 502, body: 'down' } : { body: url.startsWith('api/data') ? data([good(now - 60)], 48) : list })
  await p.settle()
  down = true
  await p.run('load()')
  p.el('#range').buttons.find(b => b.dataset.h === '6').onclick()
  assert.match(p.el('#range').innerHTML, /data-h="6" class="on"/)
  assert.doesNotMatch(p.el('#range').innerHTML, /data-h="48" class="on"/)
})
