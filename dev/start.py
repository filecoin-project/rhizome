#!/usr/bin/env python3
"""Start the loopback Rhizome devnet with pre-provisioned Skiff destinations."""
import argparse
import base64
from contextlib import ExitStack
from dataclasses import dataclass
import json
import os
from pathlib import Path
import re
import secrets
import shlex
import shutil
import signal
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace
from urllib.error import URLError
from urllib.request import Request, urlopen
import uuid

ROOT = Path(__file__).resolve().parents[1]
CHAIN_ID = 31415926
RPC_ORIGIN = 'http://127.0.0.1:18545'
RPC = RPC_ORIGIN + '/rpc/v1'
RHIZOME = 'http://127.0.0.1:8080'
ADMIN = 'http://127.0.0.1:9090'
SIGNER = 'http://127.0.0.1:9091'
RHIZOME_DB = 'postgresql://curio:curio-local-only@127.0.0.1:15432/rhizome?sslmode=disable'
STATE_ARCHIVE = 'initialized.car.zst'
GENESIS_CONFIG = 'genesis.json'
DEPLOYMENT = 'deployment.json'
BACKEND_CREATION_DEPTH = 2
DATASETS_PER_PROVIDER = 2


@dataclass(frozen=True)
class Worker:
    id: str
    database: str
    cql_service: str
    cql_port: int
    http_port: int
    gui_port: int

    @property
    def origin(self):
        return f'http://127.0.0.1:{self.http_port}'


WORKERS = (
    Worker('curio-1', 'curio', 'cql', 19042, 18080, 14701),
    Worker('curio-2', 'curio_2', 'cql-2', 19043, 18081, 14702),
    Worker('curio-3', 'curio_3', 'cql-3', 19044, 18082, 14703),
    Worker('curio-4', 'curio_4', 'cql-4', 19045, 18083, 14704),
)


def run(*argv, **kwargs):
    return subprocess.run([str(arg) for arg in argv], check=True, cwd=ROOT, **kwargs)


def run_logged(log_path, *argv, **kwargs):
    with log_path.open('w') as log:
        try:
            run(*argv, stdout=log, stderr=log, **kwargs)
        except subprocess.CalledProcessError as err:
            raise RuntimeError(f'{Path(argv[0]).name} exited ({err.returncode}); see {log_path}') from err


def wait_for(label, timeout, check):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        evidence = check()
        if evidence:
            return evidence
        time.sleep(1)
    raise RuntimeError(f'Timed out waiting for {label}')


def healthy(url):
    try:
        with urlopen(url, timeout=2) as response:
            return response.status == 200
    except (URLError, TimeoutError):
        return False


def check_running(process, log):
    if process.poll() is not None:
        raise RuntimeError(f'{log.stem} exited ({process.returncode}); see {log}')


def stop(process):
    if process.poll() is None:
        os.killpg(process.pid, signal.SIGTERM)
        try:
            process.wait(timeout=15)
        except subprocess.TimeoutExpired:
            os.killpg(process.pid, signal.SIGKILL)
            process.wait()


def start_process(stack, work, name, argv, env=None):
    log = work / f'{name}.log'
    with log.open('a') as output:
        process = subprocess.Popen([str(arg) for arg in argv], cwd=ROOT, env=env,
                                   stdout=output, stderr=output, start_new_session=True)
    stack.callback(stop, process)
    return process, log


def write_env(path, values):
    with path.open('x') as f:
        for key, value in values.items():
            f.write(f'export {key}={shlex.quote(value)}\n')


def write_json(path, value):
    path.write_text(json.dumps(value, indent=2) + '\n')


def sql_literal(value):
    return "'" + value.replace("'", "''") + "'"


def setup_chain(Authorization, manifest, keys, addresses):
    auths = [Authorization(SimpleNamespace(private_key=key, rpc_url=RPC, timeout=60), manifest)
             for key in keys]
    if [auth.signer.lower() for auth in auths] != [address.lower() for address in addresses]:
        raise RuntimeError('Node account addresses do not match their keys')
    owner, msp, payer, *workers = auths
    contracts = manifest['contracts']
    fwss, registry, token, payments = (contracts[k] for k in ('fwss', 'registry', 'token', 'payments'))
    uint_bytes = lambda value: '0x' + value.to_bytes(32, 'big').hex()
    receipts = {}
    providers = [(worker.id, auth, worker.origin, 128, 32 << 30)
                 for worker, auth in zip(WORKERS, workers, strict=True)]
    for role, auth, url, minimum, maximum in [*providers, ('msp', msp, RHIZOME, 127, 64 << 10)]:
        capabilities = {
            'serviceURL': '0x' + url.encode().hex(),
            'minPieceSizeInBytes': uint_bytes(minimum),
            'maxPieceSizeInBytes': uint_bytes(maximum),
            'storagePricePerTibPerDay': uint_bytes(1),
            'minProvingPeriodInEpochs': uint_bytes(manifest['parameters']['maxProvingPeriod']),
            'location': '0x6c6f63616c',
            'paymentTokenAddress': token,
        }
        receipts[role + 'Registration'] = auth.send(
            registry, 'registerProvider(address,string,string,uint8,string[],bytes[])',
            auth.signer, f'Local {role}', 'Rhizome disposable devnet', '0',
            json.dumps(list(capabilities)), '[' + ','.join(capabilities.values()) + ']',
            value=auth.uint(registry, 'REGISTRATION_FEE()(uint256)'),
        )
        provider_id = auth.uint(registry, 'getProviderIdByAddress(address)(uint256)', auth.signer)
        if provider_id == 0:
            raise RuntimeError(f'{role} did not receive a provider ID')
        receipts[role + 'Approval'] = owner.send(fwss, 'addApprovedProvider(uint256)', str(provider_id))
        if auth.call(fwss, 'isProviderApproved(uint256)(bool)', str(provider_id)) != 'true':
            raise RuntimeError(f'{role} was not approved')

    # Fund both FilecoinPay payers with the recipe's real wrapped FIL: the
    # client pays the MSP, and the MSP pays Curio for its own replica.
    amount = str(10 * 10**18)
    for role, auth in (('Client', payer), ('Backend', msp)):
        receipts['fund' + role] = owner.send(token, 'transfer(address,uint256)', auth.signer, amount)
        receipts['approve' + role + 'PaymentToken'] = auth.send(token, 'approve(address,uint256)', payments, amount)
        receipts['deposit' + role] = auth.send(payments, 'deposit(address,address,uint256)', token, auth.signer, amount)
        receipts['approve' + role + 'PaymentOperator'] = auth.send(
            payments, 'setOperatorApproval(address,address,bool,uint256,uint256,uint256)',
            token, fwss, 'true', amount, amount, '31536000',
        )
        if int(auth.words(payments, 'accounts(address,address)', token, auth.signer)[0], 16) != int(amount):
            raise RuntimeError(f'FilecoinPay did not credit the {role.lower()} deposit')
    return receipts


def start_node(stack, work, rpc, argv, name, config_file, *flags):
    proc = start_process(stack, work, name, [*argv, '--config-out', config_file, *flags])

    def node_ready():
        check_running(*proc)
        if not config_file.is_file():
            return False
        try:
            return int(rpc(RPC, 'eth_chainId', []), 16) == CHAIN_ID
        except (URLError, TimeoutError):
            return False

    wait_for('fvm-anvil RPC', 90, node_ready)
    return proc


def prepare_chain(work, node_argv, recipe, fwss_source, assembler, Authorization, rpc):
    genesis_file = work / GENESIS_CONFIG
    with ExitStack() as init:
        start_node(init, work, rpc, node_argv, 'fvm-anvil-init', genesis_file, '--chain-id', CHAIN_ID,
                   '--timestamp', int(time.time()), '--accounts', 3 + len(WORKERS), '--mnemonic-random')
        node_info = json.loads(genesis_file.read_text())
        keys, addresses = node_info['private_keys'], node_info['available_accounts']
        if len({address.lower() for address in addresses}) != 3 + len(WORKERS):
            raise RuntimeError('Devnet requires distinct owner, MSP, payer and worker addresses')
        manifest_file = work / DEPLOYMENT
        deploy_env = os.environ | {
            'PRIVATE_KEY': keys[0],
            'PATH': f'{Path(assembler).parent}{os.pathsep}{os.environ["PATH"]}',
            'FOUNDRY_SKIP': '["test"]',
        }
        # A short period for real proofs, with room for Skiff's watcher and scheduler.
        run_logged(work / 'deploy.log', sys.executable, recipe / 'deploy_fwss.py',
                   '--rpc-url', RPC, '--source', fwss_source,
                   '--max-proving-period', '30', '--challenge-window-size', '16',
                   '--output', manifest_file, env=deploy_env)
        manifest = json.loads(manifest_file.read_text())
        receipts = setup_chain(Authorization, manifest, keys, addresses)
        write_json(work / 'funding-receipts.json', receipts)
        # This is the funded pre-service baseline; no provider dataset or live
        # database may be carried forward into a clean run.
        run(node_argv[0], 'export-state', '--rpc-url', RPC_ORIGIN, '--output', work / STATE_ARCHIVE)


def restore_chain(stack, work, rpc, node_argv, archive, genesis):
    config = work / 'node.json'
    accounts, wallet = genesis['available_accounts'], genesis['wallet']
    proc = start_node(stack, work, rpc, node_argv, 'fvm-anvil', config,
                      '--state', archive, '--block-time', '1', '--accounts', len(accounts),
                      '--mnemonic', wallet['mnemonic'], '--derivation-path', wallet['derivation_path'])
    # Restoring an older archive also restores its simulated clock.
    latest = rpc(RPC, 'eth_getBlockByNumber', ['latest', False])
    now = int(time.time())
    if int(latest['timestamp'], 16) < now - 2:
        rpc(RPC, 'evm_mine', [{'timestamp': now}])
    restored = json.loads(config.read_text())
    keys = restored['private_keys']
    if len(keys) != len(accounts) or [a.lower() for a in restored['available_accounts']] != [a.lower() for a in accounts]:
        raise RuntimeError('Chain checkpoint and saved account metadata do not match')
    return proc, keys


def start_databases(stack, work, recipe):
    project = 'rhizome-dev-' + secrets.token_hex(5)
    compose = ('docker', 'compose', '-p', project)
    template = json.loads(run(*compose, '-f', recipe / 'compose.yaml', 'config', '--format', 'json',
                              capture_output=True, text=True).stdout)
    # Writable Skiff pools plus Rhizome share this server. PostgreSQL's
    # default 100 slots are not enough.
    template['services']['postgres']['command'] = ['postgres', '-c', 'max_connections=256']
    # Writable Skiff hardcodes the CQL keyspace. Use independent Cassandra
    # nodes: multiple Scylla processes can exhaust the host's default AIO quota.
    cql = template['services'][WORKERS[0].cql_service]
    for worker in WORKERS:
        template['services'][worker.cql_service] = {
            'image': 'cassandra:4.1.7',
            'environment': {'MAX_HEAP_SIZE': '768M', 'HEAP_NEWSIZE': '128M'},
            'ports': [cql['ports'][0] | {'published': str(worker.cql_port)}],
            'volumes': [cql['volumes'][0] | {'source': worker.cql_service, 'target': '/var/lib/cassandra'}],
            'healthcheck': cql['healthcheck'],
        }
        template['volumes'][worker.cql_service] = {}
    compose_file = work / 'compose.json'
    write_json(compose_file, template)
    compose += ('-f', compose_file)
    # Only remove containers and volumes created by this invocation.
    stack.callback(subprocess.run, [str(x) for x in (*compose, 'down', '--volumes')], cwd=ROOT)
    run(*compose, 'up', '-d', '--wait', '--wait-timeout', '180')
    for worker in WORKERS:
        run(*compose, 'exec', '-T', worker.cql_service, 'cqlsh', '-e',
            "CREATE KEYSPACE curio WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1};")
    sql = (*compose, 'exec', '-T', 'postgres', 'psql', '-XAt', '-v', 'ON_ERROR_STOP=1', '-U', 'curio')
    run(*sql, '-d', 'curio', '-c', 'CREATE DATABASE rhizome')
    for worker in WORKERS[1:]:
        run(*sql, '-d', 'curio', '-c', f'CREATE DATABASE {worker.database}')
    return project, compose_file, sql


def start_worker(stack, work, skiff, sql, worker, curio_env, address, key):
    directory = work / worker.id
    directory.mkdir()
    repo, storage = directory / 'repo', directory / 'pieces'
    repo.mkdir()
    storage.mkdir()
    write_json(storage / 'sectorstore.json', {'ID': str(uuid.uuid4()), 'Weight': 10,
                                             'CanSeal': True, 'CanStore': True})
    write_json(repo / 'storage.json', {'StoragePaths': [{'Path': str(storage)}]})
    argv = [skiff, '--repo-path', repo, '--data', storage, '--name', worker.id,
            '--machine-host', f'127.0.0.1:{worker.gui_port}', '--db-readonly=false']
    env = curio_env | {'CURIO_DB_NAME': worker.database, 'CURIO_DB_CASSANDRA_PORT': str(worker.cql_port)}
    sql = (*sql, '-d', worker.database)

    with ExitStack() as init:
        bootstrap = start_process(init, directory, 'bootstrap', argv, env)

        def migrated():
            check_running(*bootstrap)
            probe = subprocess.run([str(x) for x in (*sql, '-c',
                "SELECT to_regclass('eth_keys') IS NOT NULL AND EXISTS("
                "SELECT 1 FROM harmony_config WHERE title='base')")],
                capture_output=True, text=True, cwd=ROOT)
            return probe.returncode == 0 and probe.stdout.strip() == 't'

        wait_for(f'{worker.id} migrations (see {bootstrap[1]})', 90, migrated)

    config = f'''[Subsystems]
EnablePDP = true
EnableDealMarket = false
EnableWebGui = true
GuiAddress = "127.0.0.1:{worker.gui_port}"
[HTTP]
Enable = true
DelegateTLS = true
ListenAddress = "127.0.0.1:{worker.http_port}"
DomainName = "localhost"
[Market.StorageMarketConfig.IPNI]
Disable = true
DirectAnnounceURLs = []
[Apis]
StorageRPCSecret = "{base64.b64encode(os.urandom(32)).decode()}"
'''
    # Send the worker key through stdin, not psql's process arguments.
    run(*sql, input=f"""BEGIN;
SET LOCAL standard_conforming_strings = on;
INSERT INTO eth_keys(address,private_key,role) VALUES
    ({sql_literal(address)}, decode({sql_literal(key.removeprefix('0x'))},'hex'), 'pdp');
UPDATE harmony_config SET config = {sql_literal(config)} WHERE title = 'base';
COMMIT;
""", text=True, stdout=subprocess.DEVNULL)
    proc = start_process(stack, directory, 'skiff', argv, env)
    wait_for(f'{worker.id} HTTP and GUI (see {proc[1]})', 90,
             lambda: check_running(*proc) is None and healthy(worker.origin + '/pdp/ping')
             and healthy(f'http://127.0.0.1:{worker.gui_port}/'))
    return proc


def provision_dataset(payer, cast, rpc, worker, payee, client_id):
    fields = [
        {'name': 'clientDataSetId', 'type': 'uint256'},
        {'name': 'payee', 'type': 'address'},
        {'name': 'metadata', 'type': 'MetadataEntry[]'},
    ]
    signature = payer.sign('CreateDataSet', fields, {
        'clientDataSetId': str(client_id), 'payee': payee, 'metadata': [],
    })
    extra = cast('abi-encode', 'f(address,uint256,string[],string[],bytes)',
                 payer.signer, str(client_id), '[]', '[]', signature)
    # Let Skiff relay the transaction and establish its local tracking so it
    # can append and prove later. A direct verifier call would bypass tracking.
    body = json.dumps({'recordKeeper': payer.contracts['fwss'], 'extraData': extra})
    request = Request(worker.origin + '/pdp/data-sets', body.encode(), {'Content-Type': 'application/json'})
    with urlopen(request, timeout=60) as response:
        location = response.headers.get('Location', '')
        match = re.fullmatch(r'/pdp/data-sets/created/(0x[0-9a-f]{64})', location)
        if response.status != 201 or match is None:
            raise RuntimeError(f'{worker.id}: unexpected dataset creation response: {response.status} {location!r}')
    original_hash = match[1]

    def confirmed():
        with urlopen(worker.origin + location, timeout=5) as response:
            status = json.load(response)
        if status['createMessageHash'] != original_hash:
            raise RuntimeError(f'{worker.id}: creation status did not match {original_hash}')
        if status['txStatus'] == 'failed' or (status['txStatus'] == 'confirmed' and status['ok'] is False):
            raise RuntimeError(f'{worker.id}: creation failed: {status}')
        if status['txStatus'] != 'confirmed' or status['ok'] is not True or status['dataSetCreated'] is not True:
            return None
        tx_hash = status.get('confirmedTxHash', '')
        dataset_id = status.get('dataSetId')
        if not re.fullmatch(r'0x[0-9a-f]{64}', tx_hash) or not isinstance(dataset_id, int) or dataset_id <= 0:
            raise RuntimeError(f'{worker.id}: invalid confirmed creation: {status}')
        receipt = rpc(RPC, 'eth_getTransactionReceipt', [tx_hash])
        if receipt is None or int(receipt['status'], 16) != 1:
            return None
        head = int(rpc(RPC, 'eth_blockNumber', []), 16)
        if head - int(receipt['blockNumber'], 16) < BACKEND_CREATION_DEPTH:
            return None
        block = rpc(RPC, 'eth_getBlockByNumber', [receipt['blockNumber'], False])
        if block is not None and block['hash'] == receipt['blockHash']:
            return {'dataSetId': str(dataset_id), 'creationTxHash': tx_hash}
        return None

    return wait_for(f'{worker.id} dataset creation {original_hash} to reach confirmation depth', 120, confirmed)


def start(a):
    os.umask(0o077)
    state_dir = a.state_dir.resolve(strict=True) if a.state_dir else None
    if a.work_dir:
        work = a.work_dir.resolve()
        work.mkdir(mode=0o700, parents=True)
    else:
        cache = Path(os.environ.get('RHIZOME_DEV_CACHE') or
                     Path(os.environ.get('XDG_CACHE_HOME') or Path.home() / '.cache') / 'rhizome-dev')
        cache.mkdir(mode=0o700, parents=True, exist_ok=True)
        work = Path(tempfile.mkdtemp(prefix='run-', dir=cache)).resolve()
    # Skiff's piece park allocator checks a 64 GiB sector even for tiny pieces.
    if not a.chain_only and shutil.disk_usage(work).free < (64 << 30):
        raise RuntimeError(f'{work} needs 64 GiB free for Skiff piece allocation; choose --work-dir on another filesystem')
    print(f'Devnet logs and deployment: {work}', flush=True)
    recipe, anvil, skiff, fwss_source, assembler = run(
        'bash', ROOT / 'dev/prepare.sh', 'stack', stdout=subprocess.PIPE, text=True,
    ).stdout.splitlines()
    recipe = Path(recipe)
    sys.path.insert(0, str(recipe))
    from authorize import Authorization, cast, rpc

    node_argv = [anvil, '--host', '127.0.0.1', '--port', '18545']
    if a.actor_bundle:
        node_argv += ['--actor-bundle', a.actor_bundle.resolve(strict=True)]
    if state_dir is None:
        state_dir = work
        prepare_chain(work, node_argv, recipe, fwss_source, assembler, Authorization, rpc)
        if a.chain_only:
            print(f'Initialized chain saved to {work / STATE_ARCHIVE}', flush=True)
            return

    genesis = json.loads((state_dir / GENESIS_CONFIG).read_text())
    if len(genesis['available_accounts']) != 3 + len(WORKERS):
        raise RuntimeError('Chain checkpoint has the wrong provider count; regenerate it with --chain-only')
    _, msp, payer, *payees = genesis['available_accounts']
    manifest = json.loads((state_dir / DEPLOYMENT).read_text())
    if state_dir != work:
        write_json(work / DEPLOYMENT, manifest)
    c = manifest['contracts']
    archive = (state_dir / STATE_ARCHIVE).resolve(strict=True)

    bin_dir = work / 'bin'
    bin_dir.mkdir()
    run_logged(work / 'build.log', 'go', 'build', '-o', str(bin_dir) + os.sep,
               './cmd/rhizome-devsigner', './cmd/rhizome')

    with ExitStack() as stack:
        node, keys = restore_chain(stack, work, rpc, node_argv, archive, genesis)
        _, msp_key, payer_key, *worker_keys = keys
        processes = [node]

        project, compose_file, sql = start_databases(stack, work, recipe)
        curio_env = os.environ | manifest['curioEnv'] | {
            'FULLNODE_API_INFO': 'ws://127.0.0.1:18545',
            'CURIO_DB_HOST': '127.0.0.1', 'CURIO_DB_PORT': '15432',
            'CURIO_DB_USER': 'curio', 'CURIO_DB_PASSWORD': 'curio-local-only',
            'CURIO_DB_HOST_CQL': '127.0.0.1', 'CURIO_DB_LOAD_BALANCE': 'false',
            'CURIO_DEVNET_PAYMENTS_ADDRESS': c['payments'],
            'CURIO_DEVNET_USDFC_ADDRESS': c['token'],
            # Native Curio pulls require this built-in devnet override for HTTP
            # loopback sources. Never expose these test SPs beyond loopback.
            'CURIO_PULL_ALLOW_INSECURE': '1',
        }
        backend_payer = Authorization(SimpleNamespace(private_key=msp_key, rpc_url=RPC, timeout=60), manifest)
        providers, smoke_providers = [], []
        for worker, payee, key in zip(WORKERS, payees, worker_keys, strict=True):
            proc = start_worker(stack, work, skiff, sql, worker, curio_env, payee, key)
            processes.append(proc)
            registry_id = backend_payer.uint(c['registry'], 'getProviderIdByAddress(address)(uint256)', payee)
            if registry_id <= 0:
                raise RuntimeError(f'{worker.id} is missing from the backend Service Provider Registry')
            providers.append({
                'id': worker.id, 'registry_id': registry_id,
                'base_url': worker.origin, 'audience': worker.id, 'payee': payee,
                'max_size': 64 << 10, 'approved': True, 'endorsed': worker == WORKERS[0],
                'native_devnet': True,
            })
            smoke_providers.append({'id': worker.id, 'registryId': str(registry_id), 'worker': payee,
                                    'serviceURL': worker.origin, 'retrievalURL': worker.origin + '/public/'})

        # JSON is a YAML subset; avoid requiring a Python YAML dependency.
        config_file = work / 'config.yaml'
        write_json(config_file, {
            'deployments': {'devnet': {'id': str(CHAIN_ID), 'rpc_url': RPC,
                                      'pdp': c['pdp'], 'fwss': c['fwss'], 'filecoin_pay': c['payments']}},
            'clients': [{'deployment': 'devnet', 'sender': msp, 'payee': msp, 'client': payer}],
            'backend': {'deployment': 'devnet', 'payer': msp, 'creation_depth': BACKEND_CREATION_DEPTH},
            'signer_url': SIGNER, 'providers': providers,
            'grant': {'issuer': 'rhizome-dev', 'key_id': 'dev',
                      'signing_seed_file': str(work / 'grant-seed')},
            'database': {'url_file': str(work / 'database-url')},
            'http_addr': '127.0.0.1:8080', 'admin_addr': '127.0.0.1:9090',
        })
        (work / 'database-url').write_text(RHIZOME_DB + '\n')
        (work / 'grant-seed').write_text(base64.b64encode(os.urandom(32)).decode() + '\n')
        signer_env = {
            'RHIZOME_MODE': 'devnet', 'RHIZOME_CHAIN_ID': str(CHAIN_ID),
            'RHIZOME_PDP_ADDRESS': c['pdp'], 'RHIZOME_FWSS_ADDRESS': c['fwss'],
            'RHIZOME_SENDER_ADDRESS': msp, 'RHIZOME_RPC_URL': RPC,
            'RHIZOME_SIGNER_ADDR': '127.0.0.1:9091', 'RHIZOME_SIGNER_PRIVATE_KEY': msp_key,
            'RHIZOME_CURIO_PAYEE_ADDRESSES': ','.join(payees),
        }
        write_env(work / 'signer.env', signer_env)
        signer = start_process(stack, work, 'signer', [bin_dir / 'rhizome-devsigner'], os.environ | signer_env)
        processes.append(signer)

        def signer_ready():
            check_running(*signer)
            try:
                return bool(rpc(SIGNER, 'rhizome_signerInfo', []))
            except (URLError, TimeoutError):
                return False

        wait_for('devnet signer', 30, signer_ready)
        rhizome_env = os.environ | {'RHIZOME_MODE': 'devnet', 'RHIZOME_CONFIG': str(config_file)}
        run_logged(work / 'migrate.log', bin_dir / 'rhizome', 'migrate', env=rhizome_env)
        for index, (worker, provider) in enumerate(zip(WORKERS, smoke_providers, strict=True)):
            datasets = []
            for slot in range(DATASETS_PER_PROVIDER):
                # Exercise full-width FWSS IDs outside the native pull simulation
                # and the locally chosen backend append nonce ranges.
                client_id = (1 << 192) + index * DATASETS_PER_PROVIDER + slot
                dataset = provision_dataset(backend_payer, cast, rpc, worker, provider['worker'], client_id)
                run_logged(work / f'{worker.id}-register-{slot + 1}.log',
                           bin_dir / 'rhizome', 'register-backend-dataset', worker.id,
                           dataset['dataSetId'], dataset['creationTxHash'], env=rhizome_env)
                datasets.append(dataset)
            provider['backendDatasets'] = datasets
        rhizome = start_process(stack, work, 'rhizome', [bin_dir / 'rhizome', 'serve'], rhizome_env)
        processes.append(rhizome)
        wait_for('Rhizome readiness', 30,
                 lambda: check_running(*rhizome) is None and healthy(ADMIN + '/readyz'))

        # Smoke evidence is written only after every fixture is registered and
        # the service can accept admissions.
        write_json(work / 'smoke.json', {
            'rpcUrl': RPC, 'rhizomeEndpoint': f"{RHIZOME}/deployments/{CHAIN_ID}/{c['fwss'].lower()}",
            'adminEndpoint': ADMIN, 'backendCreationDepth': BACKEND_CREATION_DEPTH,
            'msp': msp, 'payer': payer, 'payerKey': payer_key, 'providers': smoke_providers,
            'chainId': CHAIN_ID, 'genesisTimestamp': int(genesis['genesis_timestamp']), 'contracts': c,
            'composeProject': project, 'composeFile': str(compose_file),
        })

        print(f'Rhizome devnet running: {work}', flush=True)
        while True:
            for proc in processes:
                check_running(*proc)
            time.sleep(1)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--work-dir', type=Path, help='New run directory; default: private directory in the dev cache')
    chain = parser.add_mutually_exclusive_group()
    chain.add_argument('--chain-only', action='store_true', help='Save the initialized chain and exit')
    chain.add_argument('--state-dir', type=Path, help='Use a saved initialized chain with fresh databases and storage')
    parser.add_argument('--actor-bundle', type=Path, help='Use an existing official v18 actors CAR instead of downloading it')
    args = parser.parse_args()
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    try:
        start(args)
    except KeyboardInterrupt:
        return
    except subprocess.CalledProcessError as err:
        parser.exit(1, f'devnet: {Path(err.cmd[0]).name} exited {err.returncode}\\n')
    except (RuntimeError, OSError) as err:
        parser.exit(1, f'devnet: {err}\n')


if __name__ == '__main__':
    main()
