import { on, once } from 'node:events'

// The disposable chain emits an initial head, then a notification after each
// block or reorg. Recheck external evidence on those events, not a fixed sleep.
export async function waitForEvidence(rpcURL, label, check, timeout) {
  const endpoint = new URL(rpcURL)
  endpoint.protocol = endpoint.protocol === 'https:' ? 'wss:' : 'ws:'
  const socket = new WebSocket(endpoint)
  const timeoutSignal = AbortSignal.timeout(timeout)
  const disconnected = new AbortController()
  const signal = AbortSignal.any([timeoutSignal, disconnected.signal])
  const closed = () => new Error(`ChainNotify closed while waiting for ${label}`)
  const onEarlyClose = () => disconnected.abort(closed())
  const onError = (event) => disconnected.abort(
    new Error(`ChainNotify WebSocket error while waiting for ${label}`, { cause: event.error }),
  )
  // Node's event helpers don't handle EventTarget errors automatically, and
  // there is no message iterator to handle close until the socket opens.
  socket.addEventListener('error', onError, { once: true })
  socket.addEventListener('close', onEarlyClose, { once: true })
  let channel
  try {
    await once(socket, 'open', { signal })
    socket.removeEventListener('close', onEarlyClose)
    const messages = on(socket, 'message', { signal, close: ['close'] })
    try {
      socket.send(JSON.stringify({ jsonrpc: '2.0', id: 1, method: 'Filecoin.ChainNotify', params: [] }))
      for await (const [event] of messages) {
        const message = JSON.parse(event.data)
        if (message.id === 1) {
          if (message.result == null || message.error) throw new Error('ChainNotify subscription rejected')
          channel = message.result
        } else if (channel != null && message.method === 'xrpc.ch.val' && message.params?.[0] === channel) {
          const evidence = await check()
          if (signal.aborted) break
          if (evidence) return evidence
        }
      }
    } finally {
      await messages.return()
    }
  } catch (err) {
    if (err.name !== 'AbortError' || !signal.aborted) throw err
  } finally {
    socket.removeEventListener('error', onError)
    socket.removeEventListener('close', onEarlyClose)
    socket.close()
  }
  if (disconnected.signal.aborted) throw disconnected.signal.reason
  if (timeoutSignal.aborted) throw new Error(`Timed out waiting for ${label}`)
  throw closed()
}

export async function getJSON(base, path, { pendingOn503 = false } = {}) {
  const response = await fetch(new URL(path, base), { signal: AbortSignal.timeout(5000), redirect: 'error' })
  if (response.status === 200) return response.json()
  await response.body?.cancel()
  if (pendingOn503 && response.status === 503) return null
  throw new Error(`GET ${path}: expected HTTP 200, got ${response.status}`)
}
