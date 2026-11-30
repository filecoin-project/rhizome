import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { createHash } from 'node:crypto'
import { mkdtemp, readFile, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { setTimeout as sleep } from 'node:timers/promises'
import { promisify } from 'node:util'
import { devnet } from '@filoz/synapse-core/chains'
import * as Piece from '@filoz/synapse-core/piece'
import * as SP from '@filoz/synapse-core/sp'
import { getDataSet } from '@filoz/synapse-core/warm-storage'
import { Synapse } from '@filoz/synapse-sdk'
import { decodeFunctionData, http, isAddressEqual, parseAbi, parseEventLogs, zeroAddress } from 'viem'
import { privateKeyToAccount } from 'viem/accounts'

const [run, mode, replayDir] = process.argv.slice(2)
const reorg = mode === '--reorg'
const runCommand = promisify(execFile)
const config = JSON.parse(await readFile(join(run, 'smoke.json'), 'utf8'))
for (const url of [config.rpcUrl, config.rhizomeEndpoint, config.adminEndpoint, config.curioServiceURL, config.retrievalURL]) {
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
// The deployed verifier has a listener argument that the pinned SDK ABI omits.
const addABI = parseAbi(['function addPieces(uint256 setId, address listenerAddr, (bytes data)[] pieces, bytes extraData)'])
const finality = 2n // Blocks after inclusion, matching the launcher's default.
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

function fixture(name, size) {
  return createHash('shake256', { outputLength: size }).update(`rhizome dev smoke: ${name}`).digest()
}

async function httpJSON(base, path) {
  const response = await fetch(new URL(path, base), { signal: AbortSignal.timeout(5000), redirect: 'error' })
  assert.equal(response.status, 200, `GET ${path}`)
  return response.json()
}

function fulfillment() {
  return httpJSON(config.adminEndpoint, '/devnet/fulfillment')
}

async function checkBytes(cid, data) {
  const download = await fetch(new URL(cid, config.retrievalURL), {
    signal: AbortSignal.timeout(30_000), redirect: 'error',
  })
  assert.equal(download.status, 200, 'Curio did not serve the stored piece')
  assert.deepEqual(Buffer.from(await download.arrayBuffer()), data, 'Curio retrieved bytes differ from the upload')
}

function pdpEvents(eventName, setId, fromBlock = 0n, toBlock = 'latest') {
  return client.getContractEvents({
    ...chain.contracts.pdp, eventName, args: { setId }, fromBlock, toBlock, strict: true,
  })
}

async function pdpTransaction(hash, sender, abi = chain.contracts.pdp.abi) {
  const [receipt, tx] = await Promise.all([
    client.getTransactionReceipt({ hash }),
    client.getTransaction({ hash }),
  ])
  assert.equal(receipt.status, 'success')
  assert(tx.to && isAddressEqual(tx.to, c.pdp), 'transaction did not target deployed PDP verifier')
  assert(isAddressEqual(tx.from, sender), 'transaction was sent by the wrong provider')
  return { receipt, ...decodeFunctionData({ abi, data: tx.input }) }
}

async function waitForBackend(uploads) {
  return waitUntil('confirmed Curio dataset and placements', async () => {
    const state = await fulfillment()
    const placements = uploads.map(({ pieceCid }) => state.placements.find(({ cid }) => cid === pieceCid))
    if (!state.backendDatasetId || placements.some((placement) => !placement)) return null
    return { dataSetId: state.backendDatasetId, placements }
  }, 90_000)
}

async function checkBackend(dir, backend, data) {
  const dataSetId = BigInt(backend.dataSetId)
  const [created, ...duplicates] = await pdpEvents('DataSetCreated', dataSetId)
  assert(created && duplicates.length === 0, 'backend dataset must have exactly one canonical creation')
  assert(isAddressEqual(created.args.storageProvider, config.worker))
  const create = await pdpTransaction(created.transactionHash, config.worker)
  assert.equal(create.functionName, 'createDataSet', 'backend must use standalone CreateDataSet, not create-and-add')
  assert(isAddressEqual(create.args[0], c.fwss))
  assert.notEqual(create.args[1], '0x', 'backend creation must carry MSP authorization')
  const dataset = await getDataSet(client, { dataSetId })
  assert(dataset && isAddressEqual(dataset.payer, config.msp) && isAddressEqual(dataset.payee, config.worker),
    'backend FWSS data set must be paid by the MSP and pay Curio')
  const tracked = await httpJSON(config.curioServiceURL, `/pdp/data-sets/${dataSetId}`)
  assert.equal(BigInt(tracked.id), dataSetId)

  const receipts = await Promise.all(backend.placements.map(async ({ cid, pieceId, txHash }, i) => {
    pieceId = BigInt(pieceId)
    const add = await pdpTransaction(txHash, config.worker, addABI)
    assert.equal(add.functionName, 'addPieces')
    assert.equal(add.args[0], dataSetId, 'Curio AddPieces must target the existing backend dataset')
    assert(isAddressEqual(add.args[1], zeroAddress), 'backend AddPieces must not create a dataset')
    assert.notEqual(add.args[3], '0x', 'backend AddPieces must carry MSP authorization')
    assert(add.receipt.blockNumber > create.receipt.blockNumber + finality,
      'Curio AddPieces was included before the standalone creation could reach finality')
    const expectedCID = Piece.from(cid).toHex()
    assert(add.args[2].some((entry) => entry.data === expectedCID), 'Curio AddPieces calldata is missing the expected CID')
    const onChainCID = await client.readContract({
      ...chain.contracts.pdp, functionName: 'getPieceCid', args: [dataSetId, pieceId],
    })
    assert.equal(onChainCID.data, expectedCID, 'backend on-chain membership has the wrong CID')
    assert(tracked.pieces.some((p) => BigInt(p.pieceId) === pieceId && p.pieceCid === cid && p.subPieceCid === cid),
      'Curio did not track a full piece with the expected commitment')
    await checkBytes(cid, data[i])
    return add.receipt
  }))
  await writeJSON(join(dir, 'backend-receipts.json'), { create: create.receipt, adds: receipts })
  return receipts.reduce((latest, receipt) => receipt.blockNumber > latest ? receipt.blockNumber : latest, 0n)
}

async function proofTarget(dataSetId, membershipBlock) {
  const leafCount = await client.readContract({
    ...chain.contracts.pdp, functionName: 'getDataSetLeafCount', args: [dataSetId], blockNumber: membershipBlock,
  })
  return { dataSetId, membershipBlock, leafCount }
}

async function checkProof({ dataSetId, membershipBlock, leafCount }, sender, recordedHashes) {
  const head = await client.getBlockNumber({ cacheTime: 0 })
  const stableHead = head - finality
  if (stableHead <= membershipBlock) return null
  const proofs = await pdpEvents('PossessionProven', dataSetId, membershipBlock, stableHead)
  const candidates = recordedHashes ? proofs.filter(({ transactionHash }) => recordedHashes.has(transactionHash.toLowerCase())) : proofs
  if (candidates.length === 0) return null
  const schedules = await pdpEvents('NextProvingPeriod', dataSetId, membershipBlock, stableHead)
  // Require a challenge range including the append without relying on the
  // randomness challenging a particular leaf.
  const proved = candidates.find((log) =>
    schedules.some((schedule) => schedule.args.leafCount === leafCount && schedule.blockNumber < log.blockNumber &&
      schedule.args.challengeEpoch <= log.blockNumber))
  if (!proved) return null
  const proof = await pdpTransaction(proved.transactionHash, sender)
  assert.equal(proof.functionName, 'provePossession')
  assert.equal(proof.args[0], dataSetId)
  assert(proof.args[1].length > 0, 'proof must carry Merkle witnesses')
  assert.equal(proof.args[1].length, proved.args.challenges.length)
  return proof.receipt
}

async function waitForClientProof(dataSetId, appendHash) {
  const receipt = await client.getTransactionReceipt({ hash: appendHash })
  const target = await proofTarget(dataSetId, receipt.blockNumber)
  return waitUntil('Rhizome client-facing provePossession', async () => {
    const state = await fulfillment()
    const recorded = new Set(state.proofs.filter(({ datasetId }) => BigInt(datasetId) === dataSetId)
      .map(({ txHash }) => txHash.toLowerCase()))
    return recorded.size && checkProof(target, config.msp, recorded)
  }, 120_000)
}

async function waitForBackendProof(dataSetId, membershipBlock) {
  const target = await proofTarget(dataSetId, membershipBlock)
  return waitUntil('Curio backend provePossession', () => checkProof(target, config.worker), 120_000)
}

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
  for (const phase of ['create', 'append']) {
    const result = results[phase]
    assert(result, `Missing ${phase} outcome in smoke evidence`)
    const before = await waitUntil(`durable ${phase} receipt`, async () => {
      const row = await storedReceipt(result.txHash)
      return row?.state === 'confirmed' ? row : null
    })
    console.log(`${phase} replay: ${await replay(dir, phase, result)}`)
    assert.deepEqual(await storedReceipt(result.txHash), before, 'exact HTTP replay changed the admission or receipt')
  }
}

async function waitUntil(label, check, timeout = 45_000) {
  const expires = performance.now() + timeout
  while (performance.now() < expires) {
    const found = await check()
    if (found) return found
    await sleep(1000)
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

  await checkBytes(upload.pieceCid.toString(), data)

  await writeJSON(join(dir, `${phase}-receipt.json`), receipt)
  return { dataSetId: upload.dataSetId, pieceId, pieceCid: upload.pieceCid.toString(), uploadId: upload.uploadId,
    txHash: upload.txHash, confirmedTxHash }
}

if (mode === '--replay') {
  const results = JSON.parse(await readFile(join(replayDir, 'result.json'), 'utf8'))
  await checkReplays(replayDir, results)
  if (results.backend) {
    assert.deepEqual(await waitForBackend([results.create, results.append]), results.backend,
      'durable backend dataset or placement identity changed across replay')
  }
} else {
  const dir = await mkdtemp(join(run, 'synapse-'))
  console.log(`Synapse evidence: ${dir}`)
  const firstData = fixture(reorg ? 'reorg/create' : 'create', 1024)
  const nextData = fixture(reorg ? 'reorg/append' : 'append', 8192)
  const create = await runUpload(dir, 'create', firstData, { payee: config.msp })
  const snapshot = reorg ? await rpc('evm_snapshot') : null
  const append = await runUpload(dir, 'append', nextData, { dataSetId: create.dataSetId })
  assert.equal(append.dataSetId, create.dataSetId)
  assert.equal(append.pieceId, create.pieceId + 1n)
  assert.notEqual(append.txHash, create.txHash)
  assert.notEqual(append.uploadId, create.uploadId)
  const results = { create, append }
  if (snapshot !== null) await exerciseReorg(dir, snapshot, append)
  await checkReplays(dir, results)
  if (reorg) {
    // Rewinding the whole node can orphan Skiff's own concurrently sent
    // transactions. This mode tests Rhizome's append recovery, not Skiff's.
    const clientProof = await waitForClientProof(create.dataSetId, append.confirmedTxHash)
    await writeJSON(join(dir, 'proof-receipts.json'), { client: clientProof })
    console.log(`Verified client proof ${clientProof.transactionHash} after append reorg.`)
  } else {
    results.backend = await waitForBackend([create, append])
    const backendDataSetId = BigInt(results.backend.dataSetId)
    assert.notEqual(backendDataSetId, create.dataSetId)
    assert.notEqual(results.backend.placements[0].pieceId, results.backend.placements[1].pieceId)
    const backendMembershipBlock = await checkBackend(dir, results.backend, [firstData, nextData])
    const [clientProof, backendProof] = await Promise.all([
      waitForClientProof(create.dataSetId, append.confirmedTxHash),
      waitForBackendProof(backendDataSetId, backendMembershipBlock),
    ])
    await writeJSON(join(dir, 'proof-receipts.json'), { client: clientProof, backend: backendProof })
    console.log(`Verified client proof ${clientProof.transactionHash} and Curio proof ${backendProof.transactionHash}.`)
  }
  await writeJSON(join(dir, 'result.json'), results)
  console.log(`Verified dataset ${create.dataSetId}, pieces ${create.pieceId}/${append.pieceId}, Curio bytes, and exact replay.`)
}
