import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { createHash } from 'node:crypto'
import { mkdtemp, readFile, writeFile } from 'node:fs/promises'
import { join } from 'node:path'
import { pathToFileURL } from 'node:url'
import { promisify } from 'node:util'
import { devnet } from '@filoz/synapse-core/chains'
import * as Piece from '@filoz/synapse-core/piece'
import * as SP from '@filoz/synapse-core/sp'
import { getDataSet } from '@filoz/synapse-core/warm-storage'
import { Synapse } from '@filoz/synapse-sdk'
import { decodeFunctionData, http, isAddressEqual, parseAbi, parseEventLogs, zeroAddress } from 'viem'
import { privateKeyToAccount } from 'viem/accounts'

const [waitModule, run, mode, replayDir] = process.argv.slice(2)
const { getJSON, waitForEvidence } = await import(pathToFileURL(waitModule).href)
const reorg = mode === '--reorg'
const runCommand = promisify(execFile)
const config = JSON.parse(await readFile(join(run, 'smoke.json'), 'utf8'))
const { rhizomeEndpoint, providers } = config
for (const url of [config.rpcUrl, rhizomeEndpoint, config.adminEndpoint]) assertLoopback(url)
const protectionTarget = 3
assert(providers.length > protectionTarget, 'smoke needs an eligible Curio provider beyond the protection target')
assert.equal(new Set(providers.map(({ id }) => id)).size, providers.length)
const backendDatasets = new Map()
for (const provider of providers) {
  const { dataSetId, creationTxHash } = provider.backendDataset
  assert.match(dataSetId, /^[1-9][0-9]*$/)
  assert.match(creationTxHash, /^0x[0-9a-f]{64}$/)
  assert(!backendDatasets.has(dataSetId), `duplicate fixture dataset ${dataSetId}`)
  backendDatasets.set(dataSetId, { provider, creationTxHash })
}
const uploadProviders = new Map(providers.map((provider) => {
  const serviceURL = assertLoopback(provider.serviceURL)
  const retrievalURL = assertLoopback(provider.retrievalURL)
  assert.equal(retrievalURL.href, new URL('/public/', serviceURL).href)
  return [serviceURL.href, provider]
}))
assert.equal(uploadProviders.size, providers.length)
assert.equal(config.chainId, devnet.id)
const account = privateKeyToAccount(config.payerKey)
assert(isAddressEqual(account.address, config.payer))
const participants = [config.msp, config.payer, ...providers.map(({ worker }) => worker)]
assert.equal(new Set(participants.map((address) => address.toLowerCase())).size, participants.length)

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
const synapse = Synapse.create({ chain, account, transport: http(config.rpcUrl) })
const client = synapse.readClient
assert.equal(await client.getChainId(), config.chainId)
const ready = await fetch(new URL('/readyz', config.adminEndpoint), { signal: AbortSignal.timeout(5000), redirect: 'error' })
assert.equal(ready.status, 200, 'Rhizome must be ready before running smoke')
await ready.body?.cancel()

function assertLoopback(url) {
  const endpoint = new URL(url)
  assert.equal(endpoint.protocol, 'http:')
  assert.equal(endpoint.hostname, '127.0.0.1', 'smoke uses only the disposable loopback stack')
  assert(!endpoint.username && !endpoint.password)
  return endpoint
}

function fixture(name, size) {
  return createHash('shake256', { outputLength: size }).update(`rhizome dev smoke: ${name}`).digest()
}

async function checkBytes(provider, cid, data) {
  const download = await fetch(new URL(cid, provider.retrievalURL), {
    signal: AbortSignal.timeout(30_000), redirect: 'error',
  })
  assert.equal(download.status, 200, `Curio ${provider.id} did not serve piece ${cid}`)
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

async function checkRegistrations() {
  const rows = await databaseJSON(`
    SELECT coalesce(json_agg(json_build_object(
      'providerId', provider_id,
      'dataSetId', assigned_dataset_id::text,
      'creationTxHash', creation_tx_hash
    )), '[]'::json)
    FROM storage_datasets
    WHERE profile = 'standard' AND accepts_additions
  `)
  assert.equal(rows.length, backendDatasets.size, 'smoke requires all fixture destinations registered before admission')
  for (const { providerId, dataSetId, creationTxHash } of rows) {
    const registration = backendDatasets.get(dataSetId)
    assert(registration, `unexpected registered backend dataset ${dataSetId}`)
    assert.equal(providerId, registration.provider.registryId)
    assert.equal(creationTxHash, registration.creationTxHash)
  }
}

async function waitForBackend(uploads) {
  const pieces = uploads.map(({ pieceCid }, index) => {
    const bytes = Piece.from(pieceCid).toHex().slice(2)
    return `(${index}, decode('${bytes}', 'hex'))`
  }).join(', ')
  return waitUntil('established standard protection for each piece', async () => {
    const rows = await databaseJSON(`
      WITH wanted(idx, cid) AS (VALUES ${pieces})
      SELECT coalesce(json_agg(json_build_object(
        'index', wanted.idx,
        'providerId', p.provider_id,
        'placementId', p.id,
        'dataSetId', d.assigned_dataset_id::text,
        'creationTxHash', d.creation_tx_hash,
        'pieceId', p.piece_id::text,
        'txHash', b.effect_tx_hash
      ) ORDER BY wanted.idx, p.provider_id, p.id), '[]'::json)
      FROM wanted
      JOIN storage_established_placements p ON p.piece_cid = wanted.cid AND p.required_profile = 'standard'
      JOIN storage_batches b ON b.id = p.batch_id
      JOIN storage_datasets d ON d.id = b.dataset_id
    `)
    const covered = uploads.map((_, index) =>
      [...new Set(rows.filter((row) => row.index === index).map(({ providerId }) => providerId))].sort())
    if (covered.some((ids) => ids.length < protectionTarget)) return null
    assert(covered.every((ids) => ids.length === protectionTarget), 'protection target counts distinct SPs, not destinations')
    const statuses = await Promise.all(uploads.map(({ pieceCid }) =>
      getJSON(config.adminEndpoint, `/storage/protection/${pieceCid}`, { pendingOn503: true })))
    if (statuses.some((status) => !status || status.establishedProviders.length < protectionTarget || status.plannedProviders.length > 0)) {
      return null
    }
    for (const [index, status] of statuses.entries()) {
      assert.deepEqual(status.establishedProviders, covered[index], 'protection status must match established memberships')
    }
    for (const row of rows) {
      const registration = backendDatasets.get(row.dataSetId)
      assert(registration, `placement used a backend dataset not provisioned by this run: ${row.dataSetId}`)
      assert.equal(row.providerId, registration.provider.registryId)
      assert.equal(row.creationTxHash, registration.creationTxHash)
    }
    return rows
  }, 120_000)
}

async function checkBackend(dataSetId, placements, pieces) {
  const { provider, creationTxHash } = backendDatasets.get(dataSetId)
  const { id, worker, serviceURL } = provider
  dataSetId = BigInt(dataSetId)
  assert.equal(new Set(placements.map(({ pieceId }) => pieceId)).size, placements.length)
  const [created, ...duplicates] = await pdpEvents('DataSetCreated', dataSetId)
  assert(created && duplicates.length === 0, 'backend dataset must have exactly one canonical creation')
  assert.equal(created.transactionHash, creationTxHash, 'backend placement did not use the registered creation')
  assert(isAddressEqual(created.args.storageProvider, worker))
  const create = await pdpTransaction(created.transactionHash, worker)
  assert.equal(create.functionName, 'createDataSet', 'backend must use standalone CreateDataSet, not create-and-add')
  assert(isAddressEqual(create.args[0], c.fwss))
  assert.notEqual(create.args[1], '0x', 'backend creation must carry MSP authorization')
  const dataset = await getDataSet(client, { dataSetId })
  assert(dataset && isAddressEqual(dataset.payer, config.msp) && isAddressEqual(dataset.payee, worker),
    `backend FWSS dataset must be paid by the MSP and pay Curio ${id}`)
  const tracked = await getJSON(serviceURL, `/pdp/data-sets/${dataSetId}`)
  assert.equal(BigInt(tracked.id), dataSetId)

  const receipts = await Promise.all(placements.map(async ({ index, pieceId, txHash }) => {
    const { cid, bytes } = pieces[index]
    pieceId = BigInt(pieceId)
    const add = await pdpTransaction(txHash, worker, addABI)
    assert.equal(add.functionName, 'addPieces')
    assert.equal(add.args[0], dataSetId, 'Curio AddPieces must target the existing backend dataset')
    assert(isAddressEqual(add.args[1], zeroAddress), 'backend AddPieces must not create a dataset')
    assert.notEqual(add.args[3], '0x', 'backend AddPieces must carry MSP authorization')
    assert(add.receipt.blockNumber > create.receipt.blockNumber + BigInt(config.backendCreationDepth),
      'Curio AddPieces was included before the registered creation could reach confirmation depth')
    const expectedCID = Piece.from(cid).toHex()
    assert(add.args[2].some((entry) => entry.data === expectedCID), 'Curio AddPieces calldata is missing the expected CID')
    const onChainCID = await client.readContract({
      ...chain.contracts.pdp, functionName: 'getPieceCid', args: [dataSetId, pieceId],
    })
    assert.equal(onChainCID.data, expectedCID, 'backend on-chain membership has the wrong CID')
    assert(tracked.pieces.some((p) => BigInt(p.pieceId) === pieceId && p.pieceCid === cid && p.subPieceCid === cid),
      'Curio did not track a full piece with the expected commitment')
    await checkBytes(provider, cid, bytes)
    return add.receipt
  }))
  const membershipBlock = receipts.reduce((latest, receipt) => receipt.blockNumber > latest ? receipt.blockNumber : latest, 0n)
  return { receipts: { create: create.receipt, adds: receipts }, membershipBlock }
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
    const state = await getJSON(config.adminEndpoint, '/devnet/fulfillment', { pendingOn503: true })
    if (!state) return null
    const recorded = new Set(state.proofs.filter(({ datasetId }) => BigInt(datasetId) === dataSetId)
      .map(({ txHash }) => txHash.toLowerCase()))
    return recorded.size && checkProof(target, config.msp, recorded)
  }, 120_000)
}

async function waitForBackendProof(provider, dataSetId, membershipBlock) {
  const target = await proofTarget(dataSetId, membershipBlock)
  return waitUntil(`Curio ${provider.id} backend provePossession`, () => checkProof(target, provider.worker), 120_000)
}

async function writeJSON(path, data) {
  await writeFile(path, JSON.stringify(data, (_, value) => typeof value === 'bigint' ? value.toString() : value, 2) + '\n', {
    flag: 'wx', mode: 0o600,
  })
}

function submit({ serviceURL, commit, uploadIds }, signal) {
  assert.equal(serviceURL, rhizomeEndpoint, 'saved commit points to a different Rhizome deployment')
  return SP.submitCommit(synapse.client, { serviceURL, commit, rhizome: { uploadIds }, retryCount: 0, signal })
}

async function replay(dir, phase, expected) {
  const record = JSON.parse(await readFile(join(dir, `${phase}-signed.json`), 'utf8'))
  assert.deepEqual(record.uploadIds, [expected.uploadId])
  const submitted = await submit(record, AbortSignal.timeout(30_000))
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
    assert.deepEqual(before.uploads, [{
      uploadId: result.uploadId, providerId: result.uploadProviderId, pieceCidHex: Piece.from(result.pieceCid).toHex().slice(2),
    }])
    assert.deepEqual(before.memberships, [{ dataSetId: String(result.dataSetId), pieceId: String(result.pieceId) }])
    console.log(`${phase} replay: ${await replay(dir, phase, result)}`)
    assert.deepEqual(await storedReceipt(result.txHash), before, 'exact HTTP replay changed the admission or receipt')
  }
}

function waitUntil(label, check, timeout = 45_000) {
  return waitForEvidence(config.rpcUrl, label, check, timeout)
}

async function databaseJSON(query) {
  assert.match(config.composeProject, /^rhizome-dev-[0-9a-f]{10}$/)
  const { stdout } = await runCommand('docker', [
    'compose', '-p', config.composeProject, '-f', config.composeFile, 'exec', '-T', 'postgres',
    'psql', '-XAt', '-v', 'ON_ERROR_STOP=1', '-U', 'curio', '-d', 'rhizome', '-c', query,
  ], { timeout: 5000 })
  return stdout.trim() ? JSON.parse(stdout) : null
}

function storedReceipt(hash) {
  assert.match(hash, /^0x[0-9a-fA-F]{64}$/)
  return databaseJSON(`
      SELECT json_build_object(
        'id', a.id,
        'requestId', tx.id,
        'state', CASE WHEN tx.state = 'confirmed' AND ci.admission_id IS NULL
                      THEN 'pending' ELSE tx.state END,
        'nonce', tx.sender_nonce::text,
        'blockHash', tx.receipt_block_hash,
        'attempts', (SELECT count(*) FROM tx_attempts WHERE request_id = tx.id),
        'uploads', (SELECT json_agg(json_build_object('uploadId', e.upload_id, 'providerId', u.provider_id,
          'pieceCidHex', encode(e.piece_cid, 'hex')) ORDER BY e.entry_index) FROM client_entries e
          JOIN client_uploads u ON (u.id, u.client, u.chain_id) = (e.upload_id, e.client, e.chain_id)
          WHERE e.admission_id = a.id),
        'memberships', (SELECT coalesce(json_agg(json_build_object('dataSetId', ci.dataset_id::text,
          'pieceId', (ci.first_piece_id + e.entry_index)::text) ORDER BY e.entry_index), '[]'::json)
          FROM client_entries e WHERE e.admission_id = ci.admission_id)
      )
      FROM tx_attempts origin
      JOIN tx_requests tx ON tx.id = origin.request_id
      JOIN client_admissions a ON a.id = tx.id
      LEFT JOIN client_applicable_inclusions ci ON ci.admission_id = a.id
      WHERE origin.chain_id = ${config.chainId} AND origin.signed_hash = '${hash.toLowerCase()}'
    `)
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
  assert.equal(reconciled.requestId, first.requestId)
  assert.equal(reconciled.nonce, first.nonce)
  assert.equal(reconciled.attempts, first.attempts)
  assert.deepEqual(reconciled.memberships, first.memberships)
  const piece = await client.readContract({
    ...chain.contracts.pdp, functionName: 'getPieceCid', args: [append.dataSetId, append.pieceId],
  })
  assert.equal(piece.data, Piece.from(append.pieceCid).toHex())
  await writeJSON(join(dir, 'append-reorg.json'), { before: first, after: reconciled, receipt: canonical })
  console.log(`Append reconciled on new canonical block ${canonical.blockHash} with original hash and nonce.`)
}

async function runUpload(dir, phase, data, existing) {
  const create = phase === 'create'
  console.log(create ? 'Uploading first piece and creating dataset' : `Appending to dataset ${existing.dataSetId}`)
  const signal = AbortSignal.timeout(120_000)
  const expectedCID = (await Piece.calculate(data)).toString()
  const preflight = await fetch(`${rhizomeEndpoint}/uploads/preflight`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ size: data.length, pieceCid: expectedCID }),
    signal,
    redirect: 'error',
  })
  if (preflight.status !== 200) {
    throw new Error(`Rhizome upload preflight returned HTTP ${preflight.status}: ${await preflight.text()}`)
  }
  const { uploadId, uploadProtocol, serviceURL, creationUrl, maxSize } = await preflight.json()
  assert.match(uploadId, /^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/)
  assert.equal(uploadProtocol, 'curio-pdp-streaming')
  const provider = uploadProviders.get(assertLoopback(serviceURL).href)
  assert(provider, 'preflight did not select a configured Curio provider')
  assert.equal(creationUrl, new URL('/pdp/piece/uploads', serviceURL).href)
  assert(maxSize >= data.length)
  const upload = await SP.uploadPieceStreaming({
    serviceURL,
    data: new ReadableStream({
      start(controller) {
        controller.enqueue(data)
        controller.close()
      },
    }),
    size: data.length,
    waitForParked: true,
    retryCount: 0,
    signal,
  })
  assert.equal(upload.pieceCid.toString(), expectedCID, 'SDK PieceCID differs from input bytes')
  assert.equal(upload.size, data.length, 'SDK upload reported the wrong byte length')

  const pieces = [{ pieceCid: upload.pieceCid }]
  const commit = create
    ? await SP.prepareCreateDataSetAndAddPieces(synapse.client, { payee: config.msp, pieces })
    : await SP.prepareAddPieces(synapse.client, {
      dataSetId: existing.dataSetId,
      clientDataSetId: BigInt(existing.clientDataSetId),
      pieces,
    })
  const record = { serviceURL: rhizomeEndpoint, commit, uploadIds: [uploadId] }
  await writeJSON(join(dir, `${phase}-signed.json`), record)
  const submitted = await submit(record, signal)
  const waitOptions = { ...submitted, client, payer: commit.payer, timeout: 120_000, signal }
  const outcome = await (create ? SP.waitForCreateDataSetAddPieces(waitOptions) : SP.waitForAddPieces(waitOptions))
  assert.equal(outcome.pieceIds.length, 1)
  const confirmedTxHash = outcome.confirmedTxHash ?? outcome.txHash
  const receipt = await client.getTransactionReceipt({ hash: confirmedTxHash })
  assert.equal(receipt.status, 'success')
  assert(isAddressEqual(receipt.from, config.msp), 'Curio worker or payer sent the client-facing transaction')
  assert(receipt.to && isAddressEqual(receipt.to, c.pdp), 'transaction did not target deployed PDP verifier')

  const fwssLogs = receipt.logs.filter((log) => isAddressEqual(log.address, c.fwss))
  const created = parseEventLogs({ abi: chain.contracts.fwss.abi, eventName: 'DataSetCreated', logs: fwssLogs })
  assert.equal(created.length, create ? 1 : 0, 'only the combined operation can emit DataSetCreated')
  if (create) {
    assert.equal(created[0].args.dataSetId, outcome.dataSetId)
    assert(isAddressEqual(created[0].args.payer, config.payer))
    assert(isAddressEqual(created[0].args.payee, config.msp))
  }
  const [pieceId] = outcome.pieceIds
  const onChainCID = await client.readContract({
    ...chain.contracts.pdp, functionName: 'getPieceCid', args: [outcome.dataSetId, pieceId],
  })
  assert.equal(onChainCID.data, upload.pieceCid.toHex(), 'on-chain membership has the wrong PieceCID')
  const dataset = await getDataSet(client, { dataSetId: outcome.dataSetId })
  assert(dataset && isAddressEqual(dataset.payer, config.payer) && isAddressEqual(dataset.payee, config.msp),
    'FWSS dataset does not reflect payer and MSP roles')

  await checkBytes(provider, expectedCID, data)

  await writeJSON(join(dir, `${phase}-receipt.json`), receipt)
  if (create) {
    const dataSetID = String(outcome.dataSetId)
    const firstPieceID = String(pieceId)
    await waitUntil('applicable client dataset creation before append', async () => {
      const row = await storedReceipt(outcome.txHash)
      return row?.state === 'confirmed' && row.blockHash === receipt.blockHash &&
        row.memberships[0]?.dataSetId === dataSetID && row.memberships[0].pieceId === firstPieceID
    })
  }
  return { dataSetId: outcome.dataSetId, clientDataSetId: commit.clientDataSetId, pieceId, pieceCid: expectedCID,
    uploadId, uploadProviderId: provider.registryId, txHash: outcome.txHash, confirmedTxHash }
}

await checkRegistrations()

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
  const create = await runUpload(dir, 'create', firstData)
  const snapshot = reorg ? await rpc('evm_snapshot') : null
  // Separate the two backend batches so shared providers append twice to
  // their one writable dataset.
  const firstBackend = reorg ? null : await waitForBackend([create])
  const append = await runUpload(dir, 'append', nextData, create)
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
    const byDataset = new Map()
    const firstByProvider = new Map(firstBackend.map((row) => [row.providerId, row]))
    assert.deepEqual(results.backend.filter(({ index }) => index === 0), firstBackend,
      'appending changed established placements for the first piece')
    for (const row of results.backend) {
      assert.notEqual(BigInt(row.dataSetId), create.dataSetId, 'a backend dataset must not be the client-facing dataset')
      const firstPlacement = firstByProvider.get(row.providerId)
      if (row.index === 1 && firstPlacement) {
        assert.equal(row.dataSetId, firstPlacement.dataSetId, `Curio ${row.providerId} changed its backend dataset`)
        assert.notEqual(row.txHash, firstPlacement.txHash, `Curio ${row.providerId} did not append in a separate batch`)
      }
      if (!byDataset.has(row.dataSetId)) byDataset.set(row.dataSetId, [])
      byDataset.get(row.dataSetId).push(row)
    }
    await waitUntil('FWSS nonce audit completion for the established batches', async () => {
      const placements = results.backend.map(({ placementId }) => `'${placementId}'::uuid`).join(', ')
      return databaseJSON(`
        SELECT to_json(bool_and(b.audit_after IS NULL)) FROM storage_established_placements p
        JOIN storage_batches b ON b.id = p.batch_id WHERE p.id IN (${placements})
        HAVING count(*) = ${results.backend.length}
      `)
    })
    const pieces = [{ cid: create.pieceCid, bytes: firstData }, { cid: append.pieceCid, bytes: nextData }]
    const backend = await Promise.all([...byDataset].map(async ([dataSetId, placements]) =>
      [dataSetId, await checkBackend(dataSetId, placements, pieces)]))
    await writeJSON(join(dir, 'backend-receipts.json'), Object.fromEntries(backend.map(([dataSetId, { receipts }]) =>
      [dataSetId, receipts])))
    const [clientProof, ...backendProofs] = await Promise.all([
      waitForClientProof(create.dataSetId, append.confirmedTxHash),
      ...backend.map(([dataSetId, { membershipBlock }]) =>
        waitForBackendProof(backendDatasets.get(dataSetId).provider, BigInt(dataSetId), membershipBlock)),
    ])
    await writeJSON(join(dir, 'proof-receipts.json'), {
      client: clientProof,
      backend: Object.fromEntries(backend.map(([dataSetId], index) => [dataSetId, backendProofs[index]])),
    })
    console.log(`Verified client proof ${clientProof.transactionHash} and ${backendProofs.length} Curio proofs.`)
  }
  await writeJSON(join(dir, 'result.json'), results)
  console.log(`Verified dataset ${create.dataSetId}, pieces ${create.pieceId}/${append.pieceId}, Curio bytes, and exact replay.`)
}
