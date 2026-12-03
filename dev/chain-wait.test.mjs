import assert from 'node:assert/strict'
import { once } from 'node:events'
import { createServer } from 'node:http'
import { setImmediate } from 'node:timers/promises'
import test from 'node:test'
import { getJSON, waitForEvidence } from './chain-wait.mjs'

const rpcURL = 'http://127.0.0.1:1234/rpc/v1'
const label = 'fulfillment evidence'
const timeout = 5000

function socketFixture(t) {
  const sent = Promise.withResolvers()
  const socket = new class extends EventTarget {
    open() {
      this.dispatchEvent(new Event('open'))
      return sent.promise
    }

    send(data) {
      sent.resolve(JSON.parse(data))
    }

    message(payload) {
      this.dispatchEvent(new MessageEvent('message', { data: JSON.stringify(payload) }))
    }

    head(channel, type, height) {
      this.message({ method: 'xrpc.ch.val', params: [channel, [{ Type: type, Val: { Height: height } }]] })
    }

    close() {
      this.dispatchEvent(new CloseEvent('close'))
    }
  }()
  t.mock.method(globalThis, 'WebSocket', function () { return socket })
  return socket
}

function unexpectedCheck() {
  assert.fail('checked evidence without a head notification on the subscribed channel')
}

test('checks evidence on the initial and subsequent heads on the subscribed channel', async (t) => {
  const socket = socketFixture(t)
  let checks = 0
  let evidence = null
  const waiting = waitForEvidence(rpcURL, label, async () => {
    checks++
    return evidence
  }, timeout)

  const request = await socket.open()
  assert.equal(request.method, 'Filecoin.ChainNotify')
  socket.message({ id: request.id, result: 7 })
  socket.head(7, 'current', 41)
  await setImmediate()
  assert.equal(checks, 1)

  socket.head(8, 'apply', 42)
  socket.message({ method: 'unrelated', params: [7] })
  await setImmediate()
  assert.equal(checks, 1)

  evidence = { fulfilled: true }
  socket.head(7, 'apply', 42)
  assert.equal(await waiting, evidence)
  assert.equal(checks, 2)
})

test('reports a rejected ChainNotify subscription', async (t) => {
  const socket = socketFixture(t)
  const rejected = assert.rejects(waitForEvidence(rpcURL, label, unexpectedCheck, timeout), {
    message: 'ChainNotify subscription rejected',
  })
  const request = await socket.open()
  socket.message({ id: request.id, error: { code: -32601, message: 'Method not found' } })
  await rejected
})

for (const opened of [false, true]) {
  const stage = opened ? 'after opening' : 'before opening'

  test(`reports a WebSocket error ${stage}`, async (t) => {
    const socket = socketFixture(t)
    const cause = new Error('connection reset')
    const rejected = assert.rejects(waitForEvidence(rpcURL, label, unexpectedCheck, timeout), {
      message: `ChainNotify WebSocket error while waiting for ${label}`,
      cause,
    })
    if (opened) await socket.open()
    socket.dispatchEvent(new ErrorEvent('error', { error: cause, message: cause.message }))
    await rejected
  })

  test(`reports a WebSocket close ${stage}`, async (t) => {
    const socket = socketFixture(t)
    const rejected = assert.rejects(waitForEvidence(rpcURL, label, unexpectedCheck, timeout), {
      message: `ChainNotify closed while waiting for ${label}`,
    })
    if (opened) await socket.open()
    socket.close()
    await rejected
  })
}

test('getJSON treats only opted-in 503 responses as pending and reads subsequent evidence', async (t) => {
  let attempts = 0
  const server = createServer((request, response) => {
    if (request.url !== '/evidence') {
      response.writeHead(404).end()
    } else if (++attempts !== 3) {
      response.writeHead(503).end('pending')
    } else {
      response.writeHead(200, { 'content-type': 'application/json' }).end('{"fulfilled":true}')
    }
  })
  t.after(() => new Promise((resolve, reject) => {
    server.close((error) => error ? reject(error) : resolve())
  }))
  server.listen(0, '127.0.0.1')
  await once(server, 'listening')
  const base = `http://127.0.0.1:${server.address().port}`
  const options = { pendingOn503: true }

  await assert.rejects(getJSON(base, '/evidence'), /expected HTTP 200, got 503/)
  assert.equal(await getJSON(base, '/evidence', options), null)
  assert.deepEqual(await getJSON(base, '/evidence', options), { fulfilled: true })
  await assert.rejects(getJSON(base, '/missing', options), /expected HTTP 200, got 404/)
})
