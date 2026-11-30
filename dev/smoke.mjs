import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { randomBytes } from 'node:crypto'
import { mkdtemp, readFile, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { setTimeout as sleep } from 'node:timers/promises'
import { promisify } from 'node:util'
import { devnet } from '@filoz/synapse-core/chains'
import * as Piece from '@filoz/synapse-core/piece'
import * as SP from '@filoz/synapse-core/sp'
import { getDataSet } from '@filoz/synapse-core/warm-storage'
import { Synapse } from '@filoz/synapse-sdk'
import { http, isAddressEqual, parseEventLogs } from 'viem'
import { privateKeyToAccount } from 'viem/accounts'

const [run, mode, replayDir] = process.argv.slice(2)
const reorg = mode === '--reorg'
const runCommand = promisify(execFile)
const config = JSON.parse(await readFile(join(run, 'smoke.json'), 'utf8'))
for (const url of [config.rpcUrl, config.rhizomeEndpoint, config.adminEndpoint, config.retrievalURL]) {
  const endpoint = new URL(url)
  assert.equal(endpoint.protocol, 'http:')
  assert.equal(endpoint.hostname, '127.0.0.1', 'smoke uses only the disposable loopback stack')
  assert(!endpoint.username && !endpoint.password)
}
assert.equal(config.chainId, devnet.id)
const account = privateKeyToAccount(config.payerKey)
assert(isAddressEqual(account.address, config.payer))
assert.equal(new Set([config.worker, config.msp, config.payer].map((address) => address.toLowerCase())).size, 3)

const c = config.contracts
const chain = {
  ...devnet,
  rpcUrls: { default: { http: [config.rpcUrl] } },
  blockTime: 1000,
  genesisTimestamp: config.genesisTimestamp,
  contracts: {
    ...devnet.contracts,
    usdfc: { ...devnet.contracts.usdfc, address: c.token }, // Recipe's real wrapped FIL, not USDFC.
    filecoinPay: { ...devnet.contracts.filecoinPay, address: c.payments },
    fwss: { ...devnet.contracts.fwss, address: c.fwss },
    fwssView: { ...devnet.contracts.fwssView, address: c.view },
    pdp: { ...devnet.contracts.pdp, address: c.pdp },
    serviceProviderRegistry: { ...devnet.contracts.serviceProviderRegistry, address: c.registry },
    sessionKeyRegistry: { ...devnet.contracts.sessionKeyRegistry, address: c.sessionKeys },
  },
}
const synapse = Synapse.create({ chain, account, transport: http(config.rpcUrl), withCDN: false, pieceBatching: false })
const client = synapse.readClient
const { rhizomeEndpoint, token } = config
assert.equal(await client.getChainId(), config.chainId)
const ready = await fetch(new URL('/readyz', config.adminEndpoint), { signal: AbortSignal.timeout(5000) })
assert.equal(ready.status, 200, 'Rhizome must be ready before running smoke')
await ready.body?.cancel()

async function writeJSON(path, data) {
  await writeFile(path, JSON.stringify(data, (_, value) => typeof value === 'bigint' ? value.toString() : value, 2) + '\n', {
    flag: 'wx', mode: 0o600,
  })
}

async function replay(dir, phase, expected) {
  const record = JSON.parse(await readFile(join(dir, `${phase}-signed.json`), 'utf8'))
  assert.deepEqual(record.uploadIds, [expected.uploadId])
  const submitted = await SP.submitCommit(synapse.client, {
    serviceURL: rhizomeEndpoint,
    commit: record.commit,
    rhizome: { token, uploadIds: record.uploadIds },
    retryCount: 0,
    signal: AbortSignal.timeout(30_000),
  })
  assert.equal(submitted.txHash, expected.txHash, `exact ${phase} replay must return the original submission hash`)
  return submitted.txHash
}

async function checkReplays(dir, results) {
  const before = await client.getTransactionCount({ address: config.msp, blockTag: 'pending' })
  for (const phase of ['create', 'append']) {
    assert(results[phase], `Missing ${phase} outcome in smoke evidence`)
    console.log(`${phase} replay: ${await replay(dir, phase, results[phase])}`)
  }
  assert.equal(await client.getTransactionCount({ address: config.msp, blockTag: 'pending' }), before,
    'exact replays must not submit a second transaction')
}

async function waitUntil(label, check) {
  const expires = performance.now() + 45_000
  while (performance.now() < expires) {
    const found = await check()
    if (found) return found
    await sleep(400)
  }
  throw new Error(`Timed out waiting for ${label}`)
}

async function storedReceipt(hash) {
  assert.match(hash, /^0x[0-9a-fA-F]{64}$/)
  assert.match(config.composeProject, /^rhizome-dev-[0-9a-f]{10}$/)
  const { stdout } = await runCommand('docker', [
    'compose', '-p', config.composeProject, '-f', config.composeFile, 'exec', '-T', 'postgres',
    'psql', '-XAt', '-v', 'ON_ERROR_STOP=1', '-U', 'curio', '-d', 'rhizome', '-c', `
      SELECT json_build_object('id', id, 'state', state, 'nonce', sender_nonce::text,
          'blockHash', receipt_block_hash, 'history', (
              SELECT count(*) FROM rhizome_receipts r WHERE r.admission_id = a.id))
      FROM rhizome_admissions a WHERE lower(signed_hash) = '${hash.toLowerCase()}'`,
  ], { timeout: 5000 })
  return stdout.trim() ? JSON.parse(stdout) : null
}

async function rpc(method, params = []) {
  return client.request({ method, params })
}

async function exerciseReorg(dir, snapshot, append) {
  const original = await client.getTransactionReceipt({ hash: append.confirmedTxHash })
  const first = await waitUntil('persisted append receipt', async () => {
    const row = await storedReceipt(append.txHash)
    return row?.state === 'confirmed' && row.blockHash === original.blockHash ? row : null
  })
  const originalBlock = await client.getBlock({ blockHash: original.blockHash })
  assert.equal(await rpc('evm_revert', [snapshot]), true)
  // Force a branch distinct from the original even if fvm-anvil would otherwise
  // repeat the same block timestamps and transaction order after the revert.
  await rpc('evm_mine', [{ timestamp: Number(originalBlock.timestamp + 60n) }])
  const canonical = await waitUntil('append receipt on the new fork', async () => {
    const receipt = await rpc('eth_getTransactionReceipt', [append.txHash])
    return receipt && receipt.blockHash !== original.blockHash ? receipt : null
  })
  assert.equal(BigInt(canonical.status), 1n)
  assert.equal(canonical.transactionHash, append.txHash)
  const tx = await client.getTransaction({ hash: append.txHash })
  assert.equal(String(tx.nonce), first.nonce)
  const reconciled = await waitUntil('persisted reconciled append receipt', async () => {
    const row = await storedReceipt(append.txHash)
    return row?.state === 'confirmed' && row.blockHash === canonical.blockHash ? row : null
  })
  assert.equal(reconciled.id, first.id)
  assert.equal(reconciled.nonce, first.nonce)
  assert.equal(reconciled.history, first.history + 1)
  const piece = await client.readContract({
    ...chain.contracts.pdp, functionName: 'getPieceCid', args: [append.dataSetId, append.pieceId],
  })
  assert.equal(piece.data, Piece.from(append.pieceCid).toHex())
  await writeJSON(join(dir, 'append-reorg.json'), { before: first, after: reconciled, receipt: canonical })
  console.log(`Append reconciled on new canonical block ${canonical.blockHash} with original hash and nonce.`)
}

async function runUpload(dir, phase, data, datasetOptions) {
  const create = phase === 'create'
  console.log(create ? 'Uploading first piece and creating dataset' : `Appending to dataset ${datasetOptions.dataSetId}`)
  const upload = await synapse.storage.upload(data, {
    rhizomeEndpoint,
    token,
    ...datasetOptions,
    withCDN: create ? false : undefined,
    signal: AbortSignal.timeout(120_000),
    onCommitPrepared: (commit, uploadIds) => writeJSON(join(dir, `${phase}-signed.json`), { commit, uploadIds }),
  })
  assert.equal(upload.isNewDataSet, create)
  assert.equal(upload.pieceIds.length, 1)
  assert.equal(upload.pieceCid.toString(), (await Piece.calculate(data)).toString(), 'SDK PieceCID differs from input bytes')
  assert.equal(upload.size, data.length, 'SDK upload reported the wrong byte length')
  const confirmedTxHash = upload.confirmedTxHash ?? upload.txHash
  const receipt = await client.getTransactionReceipt({ hash: confirmedTxHash })
  assert.equal(receipt.status, 'success')
  assert(isAddressEqual(receipt.from, config.msp), 'Curio worker or payer sent the client-facing transaction')
  assert(receipt.to && isAddressEqual(receipt.to, c.pdp), 'transaction did not target deployed PDP verifier')

  const fwssLogs = receipt.logs.filter((log) => isAddressEqual(log.address, c.fwss))
  const created = parseEventLogs({ abi: chain.contracts.fwss.abi, eventName: 'DataSetCreated', logs: fwssLogs })
  assert.equal(created.length, create ? 1 : 0, 'only the combined operation can emit DataSetCreated')
  if (create) {
    assert.equal(created[0].args.dataSetId, upload.dataSetId)
    assert(isAddressEqual(created[0].args.payer, config.payer))
    assert(isAddressEqual(created[0].args.payee, config.msp))
  }
  const [pieceId] = upload.pieceIds
  const onChainCID = await client.readContract({
    ...chain.contracts.pdp, functionName: 'getPieceCid', args: [upload.dataSetId, pieceId],
  })
  assert.equal(onChainCID.data, upload.pieceCid.toHex(), 'on-chain membership has the wrong PieceCID')
  const dataset = await getDataSet(client, { dataSetId: upload.dataSetId })
  assert(dataset && isAddressEqual(dataset.payer, config.payer) && isAddressEqual(dataset.payee, config.msp),
    'FWSS dataset does not reflect payer and MSP roles')

  const download = await fetch(new URL(upload.pieceCid.toString(), config.retrievalURL), {
    signal: AbortSignal.timeout(30_000), redirect: 'error',
  })
  assert.equal(download.status, 200, 'Curio did not serve the staged upload')
  assert.deepEqual(Buffer.from(await download.arrayBuffer()), data, 'Curio retrieved bytes differ from the upload')

  await writeJSON(join(dir, `${phase}-receipt.json`), receipt)
  return { dataSetId: upload.dataSetId, pieceId, pieceCid: upload.pieceCid.toString(), uploadId: upload.uploadId,
    txHash: upload.txHash, confirmedTxHash }
}

if (mode === '--replay') {
  const results = JSON.parse(await readFile(join(replayDir, 'result.json'), 'utf8'))
  await checkReplays(replayDir, results)
} else {
  const dir = await mkdtemp(join(run, 'synapse-'))
  console.log(`Synapse evidence: ${dir}`)
  const create = await runUpload(dir, 'create', randomBytes(1024), { payee: config.msp })
  const snapshot = reorg ? await rpc('evm_snapshot') : null
  const append = await runUpload(dir, 'append', randomBytes(1024), { dataSetId: create.dataSetId })
  assert.equal(append.dataSetId, create.dataSetId)
  assert.equal(append.pieceId, create.pieceId + 1n)
  assert.notEqual(append.txHash, create.txHash)
  assert.notEqual(append.uploadId, create.uploadId)
  const results = { create, append }
  await writeJSON(join(dir, 'result.json'), results)
  if (snapshot !== null) await exerciseReorg(dir, snapshot, append)
  await checkReplays(dir, results)
  console.log(`Verified dataset ${create.dataSetId}, pieces ${create.pieceId}/${append.pieceId}, Curio bytes, and exact replay.`)
}
