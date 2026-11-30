#!/usr/bin/env python3
"""Start disposable loopback fvm-anvil, writable Skiff, and Rhizome. Ctrl-C stops them."""
import argparse
import base64
from contextlib import ExitStack
import json
import os
from pathlib import Path
import secrets
import shlex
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
RPC = 'http://127.0.0.1:18545/rpc/v1'
CURIO = 'http://127.0.0.1:18080'
RHIZOME = 'http://127.0.0.1:8080'
ADMIN = 'http://127.0.0.1:9090'
SIGNER = 'http://127.0.0.1:9091'
DB = 'postgresql://curio:curio-local-only@127.0.0.1:15432/rhizome?sslmode=disable'


def run(*argv, **kwargs):
    return subprocess.run([str(arg) for arg in argv], check=True, cwd=ROOT, **kwargs)


def wait_for(label, timeout, check):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if check():
            return
        time.sleep(1)
    raise RuntimeError(f'Timed out waiting for {label}')


def healthy(url):
    try:
        with urlopen(url, timeout=2) as response:
            return response.status == 200
    except (URLError, TimeoutError):
        return False


def signer_ready(sender, verifier, fwss, curio_payee):
    request = Request(SIGNER, data=json.dumps({
        'jsonrpc': '2.0', 'id': 1, 'method': 'rhizome_signerInfo', 'params': [],
    }).encode(), headers={'Content-Type': 'application/json'})
    try:
        with urlopen(request, timeout=2) as response:
            info = json.load(response)
    except (URLError, TimeoutError):
        return False
    result = info.get('result')
    if not isinstance(result, dict) or info.get('jsonrpc') != '2.0' or info.get('id') != 1:
        raise RuntimeError('Signer did not return its readiness identity')
    expected = {'chainId': hex(CHAIN_ID), 'sender': sender, 'verifier': verifier, 'fwss': fwss,
                'curioPayee': curio_payee}
    if any(str(result.get(key)).lower() != value.lower() for key, value in expected.items()):
        raise RuntimeError('Signer readiness identity does not match the local deployment')
    return True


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



def sql_literal(value):
    return "'" + value.replace("'", "''") + "'"

def setup_chain(Authorization, manifest, keys, addresses):
    worker, msp, payer = [Authorization(SimpleNamespace(private_key=key, rpc_url=RPC, timeout=60), manifest)
                          for key in keys]
    if [auth.signer.lower() for auth in (worker, msp, payer)] != [address.lower() for address in addresses]:
        raise RuntimeError('Node account addresses do not match their keys')
    contracts = manifest['contracts']
    fwss, registry, token, payments = (contracts[k] for k in ('fwss', 'registry', 'token', 'payments'))
    uint_bytes = lambda value: '0x' + value.to_bytes(32, 'big').hex()
    receipts = {}
    for role, auth, url, minimum, maximum in (
        ('worker', worker, CURIO, 128, 32 << 30),
        ('msp', msp, RHIZOME, 127, 64 << 10),
    ):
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
        receipts[role + 'Approval'] = worker.send(fwss, 'addApprovedProvider(uint256)', str(provider_id))
        if auth.call(fwss, 'isProviderApproved(uint256)(bool)', str(provider_id)) != 'true':
            raise RuntimeError(f'{role} was not approved')

    # Fund both FilecoinPay payers with the recipe's real wrapped FIL: the
    # client pays the MSP, and the MSP pays Curio for its own replica.
    amount = str(10 * 10**18)
    for role, auth in (('Client', payer), ('Backend', msp)):
        receipts['fund' + role] = worker.send(token, 'transfer(address,uint256)', auth.signer, amount)
        receipts['approve' + role + 'PaymentToken'] = auth.send(token, 'approve(address,uint256)', payments, amount)
        receipts['deposit' + role] = auth.send(payments, 'deposit(address,address,uint256)', token, auth.signer, amount)
        receipts['approve' + role + 'PaymentOperator'] = auth.send(
            payments, 'setOperatorApproval(address,address,bool,uint256,uint256,uint256)',
            token, fwss, 'true', amount, amount, '31536000',
        )
        if int(auth.words(payments, 'accounts(address,address)', token, auth.signer)[0], 16) != int(amount):
            raise RuntimeError(f'FilecoinPay did not credit the {role.lower()} deposit')
    return receipts


def start(a):
    os.umask(0o077)
    work = a.work_dir.resolve() if a.work_dir else Path(tempfile.mkdtemp(prefix='rhizome-dev-'))
    if a.work_dir:
        work.mkdir(mode=0o700, parents=True)
    print(f'Devnet logs and deployment: {work}', flush=True)
    recipe, anvil, skiff, fwss_source, assembler = run(
        'bash', ROOT / 'dev/prepare.sh', 'stack', stdout=subprocess.PIPE, text=True,
    ).stdout.splitlines()
    recipe = Path(recipe)
    sys.path.insert(0, str(recipe))
    from authorize import Authorization, rpc

    project = 'rhizome-dev-' + secrets.token_hex(5)
    compose_file = recipe / 'compose.yaml'
    compose = ('docker', 'compose', '-p', project, '-f', compose_file)
    sql = (*compose, 'exec', '-T', 'postgres', 'psql', '-XAt', '-v', 'ON_ERROR_STOP=1', '-U', 'curio', '-d', 'curio')
    with ExitStack() as stack:
        # Only remove containers and volumes created by this invocation.
        stack.callback(lambda: subprocess.run([str(x) for x in (*compose, 'down', '--volumes')], cwd=ROOT))
        run(*compose, 'up', '-d', '--wait', '--wait-timeout', '180')
        run(*compose, 'exec', '-T', 'cql', 'cqlsh', '-e',
            "CREATE KEYSPACE curio WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1};")
        run(*sql, '-c', 'CREATE DATABASE rhizome')

        node_config = work / 'node.json'
        node, node_log = start_process(stack, work, 'fvm-anvil', [
            anvil, '--host', '127.0.0.1', '--port', '18545', '--chain-id', CHAIN_ID,
            '--timestamp', int(time.time()), '--block-time', '1', '--accounts', '3', '--config-out', node_config,
            *(['--actor-bundle', a.actor_bundle.resolve(strict=True)] if a.actor_bundle else []),
        ])

        def node_ready():
            check_running(node, node_log)
            if not node_config.is_file():
                return False
            try:
                return int(rpc(RPC, 'eth_chainId', []), 16) == CHAIN_ID
            except (URLError, TimeoutError):
                return False

        wait_for('fvm-anvil RPC', 90, node_ready)
        node_info = json.loads(node_config.read_text())
        keys = node_info['private_keys']
        worker, msp, payer = addresses = node_info['available_accounts']
        if len({address.lower() for address in addresses}) != 3:
            raise RuntimeError('Devnet requires distinct Curio worker, MSP, and payer addresses')
        manifest_file = work / 'deployment.json'
        deploy_env = os.environ | {
            'PRIVATE_KEY': keys[0],
            'PATH': f'{Path(assembler).parent}{os.pathsep}{os.environ["PATH"]}',
            'FOUNDRY_SKIP': '["test"]',
        }
        with (work / 'deploy.log').open('w') as log:
            try:
                # Keep real canary proofs quick without making Skiff's proving
                # window too narrow for its watcher and task scheduler.
                run(sys.executable, recipe / 'deploy_fwss.py', '--rpc-url', RPC, '--source', fwss_source,
                    '--max-proving-period', '30', '--challenge-window-size', '16',
                    '--output', manifest_file, env=deploy_env, stdout=log, stderr=log)
            except subprocess.CalledProcessError as err:
                raise RuntimeError(f'Contract deployment failed; see {log.name}') from err
        manifest = json.loads(manifest_file.read_text())
        receipts = setup_chain(Authorization, manifest, keys, addresses)
        (work / 'funding-receipts.json').write_text(json.dumps(receipts, indent=2) + '\n')

        curio_env = os.environ | manifest['curioEnv'] | {
            'FULLNODE_API_INFO': 'ws://127.0.0.1:18545',
            'CURIO_DB_HOST': '127.0.0.1', 'CURIO_DB_PORT': '15432', 'CURIO_DB_NAME': 'curio',
            'CURIO_DB_USER': 'curio', 'CURIO_DB_PASSWORD': 'curio-local-only',
            'CURIO_DB_HOST_CQL': '127.0.0.1', 'CURIO_DB_CASSANDRA_PORT': '19042',
            'CURIO_DB_LOAD_BALANCE': 'false',
        }
        repo, storage = work / 'repo', work / 'pieces'
        repo.mkdir()
        storage.mkdir()
        (storage / 'sectorstore.json').write_text(json.dumps({'ID': str(uuid.uuid4()), 'Weight': 10,
                                                             'CanSeal': True, 'CanStore': True}))
        (repo / 'storage.json').write_text(json.dumps({'StoragePaths': [{'Path': str(storage)}]}))
        skiff_argv = [skiff, '--repo-path', repo, '--data', storage]
        bootstrap, bootstrap_log = start_process(stack, work, 'skiff-bootstrap', skiff_argv, curio_env)

        last_migration_state = 'probe not run'

        def migrated():
            nonlocal last_migration_state
            check_running(bootstrap, bootstrap_log)
            result = subprocess.run([str(x) for x in (*sql, '-c',
                "SELECT to_regclass('eth_keys') IS NOT NULL AND EXISTS(SELECT 1 FROM harmony_config WHERE title='base')")],
                capture_output=True, text=True, cwd=ROOT)
            if result.returncode != 0:
                last_migration_state = f'PostgreSQL readiness query exited {result.returncode}'
                return False
            last_migration_state = 'Curio schema or base configuration was not visible'
            return result.stdout.strip() == 't'

        try:
            wait_for('Skiff migrations', 90, migrated)
        except RuntimeError as err:
            raise RuntimeError(f'{err}; last probe: {last_migration_state}') from err
        stop(bootstrap)
        config = '''[Subsystems]
EnablePDP = true
EnableDealMarket = false
EnableWebGui = true
GuiAddress = "127.0.0.1:14701"
[HTTP]
Enable = true
DelegateTLS = true
ListenAddress = "127.0.0.1:18080"
DomainName = "localhost"
[Market.StorageMarketConfig.IPNI]
Disable = true
DirectAnnounceURLs = []
[Apis]
StorageRPCSecret = "''' + base64.b64encode(os.urandom(32)).decode() + '"\n'
        # Send both secrets through stdin, not psql's process arguments.
        run(*sql, input=f"""BEGIN;
SET LOCAL standard_conforming_strings = on;
INSERT INTO eth_keys(address,private_key,role) VALUES
    ({sql_literal(worker)}, decode({sql_literal(keys[0].removeprefix('0x'))},'hex'), 'pdp');
UPDATE harmony_config SET config = {sql_literal(config)} WHERE title = 'base';
COMMIT;
""", text=True, stdout=subprocess.DEVNULL)
        curio, curio_log = start_process(stack, work, 'skiff', skiff_argv, curio_env)
        wait_for('writable Skiff HTTP', 90, lambda: check_running(curio, curio_log) is None and healthy(CURIO + '/pdp/ping'))

        c = manifest['contracts']
        rhizome_env = {
            'RHIZOME_MODE': 'devnet', 'RHIZOME_DATABASE_URL': DB, 'RHIZOME_RPC_URL': RPC,
            'RHIZOME_CHAIN_ID': str(CHAIN_ID), 'RHIZOME_PDP_ADDRESS': c['pdp'],
            'RHIZOME_FWSS_ADDRESS': c['fwss'], 'RHIZOME_SENDER_ADDRESS': msp, 'RHIZOME_PAYEE_ADDRESS': msp,
            'RHIZOME_CURIO_PAYEE_ADDRESS': worker,
            'RHIZOME_BACKEND_CONFIRMATIONS': '2',
            'RHIZOME_SIGNER_URL': SIGNER, 'RHIZOME_CLIENT_ADDRESS': payer,
            'RHIZOME_CLIENT_TOKEN': secrets.token_urlsafe(32), 'RHIZOME_CURIO_SERVICE_URL': CURIO,
            'RHIZOME_CURIO_RETRIEVAL_URL': CURIO + '/public/',
            'RHIZOME_HTTP_ADDR': '127.0.0.1:8080', 'RHIZOME_ADMIN_ADDR': '127.0.0.1:9090',
        }
        signer_env = {key: rhizome_env[key] for key in ('RHIZOME_MODE', 'RHIZOME_CHAIN_ID',
                      'RHIZOME_PDP_ADDRESS', 'RHIZOME_FWSS_ADDRESS', 'RHIZOME_SENDER_ADDRESS',
                      'RHIZOME_CURIO_PAYEE_ADDRESS', 'RHIZOME_RPC_URL')}
        signer_env.update(RHIZOME_SIGNER_ADDR='127.0.0.1:9091', RHIZOME_SIGNER_PRIVATE_KEY=keys[1])
        write_env(work / 'rhizome.env', rhizome_env)
        write_env(work / 'signer.env', signer_env)
        (work / 'smoke.json').write_text(json.dumps({
            'rpcUrl': RPC, 'rhizomeEndpoint': RHIZOME, 'adminEndpoint': ADMIN, 'curioServiceURL': CURIO,
            'retrievalURL': CURIO + '/public/', 'token': rhizome_env['RHIZOME_CLIENT_TOKEN'],
            'worker': worker, 'msp': msp, 'payer': payer, 'payerKey': keys[2],
            'chainId': CHAIN_ID, 'genesisTimestamp': int(node_info['genesis_timestamp']), 'contracts': c,
            'composeProject': project, 'composeFile': str(compose_file),
        }, indent=2) + '\n')

        processes = [(node, node_log), (curio, curio_log)]
        if not a.stack_only:
            # Remove any inherited signer key from the Rhizome service environment.
            service_env = {key: value for key, value in os.environ.items() if key != 'RHIZOME_SIGNER_PRIVATE_KEY'} | rhizome_env
            with (work / 'migrate.log').open('w') as log:
                try:
                    run('go', 'run', './cmd/rhizome', 'migrate', env=service_env, stdout=log, stderr=log)
                except subprocess.CalledProcessError as err:
                    raise RuntimeError(f'Rhizome migration failed; see {log.name}') from err
            signer = start_process(stack, work, 'signer', ['go', 'run', './cmd/rhizome-devsigner'], os.environ | signer_env)
            wait_for('signer identity', 90, lambda: check_running(*signer) is None and
                     signer_ready(msp, c['pdp'], c['fwss'], worker))
            rhizome = start_process(stack, work, 'rhizome', ['go', 'run', './cmd/rhizome'], service_env)
            processes.extend([signer, rhizome])

            def ready():
                for process, log in processes:
                    check_running(process, log)
                return healthy(ADMIN + '/readyz')

            wait_for('Rhizome readiness', 90, ready)
        print(f'Devnet running. Smoke: bash dev/smoke.sh {shlex.quote(str(work))}', flush=True)
        if a.stack_only:
            print('Stack only: use signer.env for rhizome-devsigner; use rhizome.env for rhizome migrate and serve.', flush=True)
        while True:
            for process, log in processes:
                check_running(process, log)
            time.sleep(1)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--work-dir', type=Path, help='New run directory; default: create a private temp directory')
    parser.add_argument('--stack-only', action='store_true', help='Leave launching Rhizome and its signer to the caller')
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
