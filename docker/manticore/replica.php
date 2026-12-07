<?php

use Analog\Analog;
use Analog\Handler\EchoConsole;
use Core\K8s\ApiClient;
use Core\K8s\Resources;
use Core\Manticore\ManticoreStreamsJson;
use Core\Manticore\ManticoreStreamsConnector;
use Core\Notifications\NotificationStub;
use Core\Notifications\Telegram;

require 'vendor/autoload.php';

Analog::handler(EchoConsole::init());

//Analog::handler (function ($info) {
//    vprintf (\Analog\Analog::$format, $info);
//
//    static $f = null;
//
//    if ($f == null) {
//        $f = fopen ('/var/lib/manticore/searchd.log', 'a+');
//
//        if (! $f) {
//            throw new \LogicException ('Could not open file for writing');
//        }
//
//        register_shutdown_function (function () use ($f) {
//            if ($f != null) {
//                fclose ($f);
//                $f = null;
//            }
//        });
//    }
//
//    if (! flock ($f, LOCK_EX)) {
//        throw new \RuntimeException ('Could not lock file');
//    }
//
//    fwrite ($f, vsprintf (\Analog\Analog::$format, $info));
//    flock ($f, LOCK_UN);
//});

$telegramToken  = null;
$telegramChatId = null;
$port           = null;
$pipeline       = null;
$hostAppend     = null;
$dev            = null;
$fields         = null;
$instance       = null;
$clusterName    = null;
$labels         = null;

include('env_reader.php');

$configmapAppendPath = '/etc/manticoresearch/conf_mount/';
$filesCheckHash      = ['rt_include.conf', 'stopwords.txt', 'exceptions.txt'];

$oldSHA1     = '';
$oldSHA1Path = '/var/lib/manticore/sha1.txt';
if (file_exists($oldSHA1Path)) {
    $oldSHA1 = file_get_contents($oldSHA1Path);
}

$mixedContent = $fields;
foreach ($filesCheckHash as $filename) {
    $fullPath = $configmapAppendPath.$filename;
    if (file_exists($fullPath)) {
        $mixedContent .= file_get_contents($fullPath);
    }
}

$needAlter = false;
if ($mixedContent !== $fields) {
    $newSHA1 = sha1($mixedContent);
    if ($newSHA1 !== $oldSHA1) {
        $needAlter = true;
        file_put_contents($oldSHA1Path, $newSHA1);
    }
}

function runAlter($needAlter)
{
    if ($needAlter) {
        Analog::log("SHA mismatch. Run alter");
        include_once 'alter.php';
    }
}


const GRASTATE = '/var/lib/manticore/grastate.dat';
const BOOTSTRAP_WAIT = '/tmp/manticore-bootstrap-wait.pid';


/** Kubernetes API errors are thrown, not exit(1): replica.php must not die on a temporary API error */
class StreamsApiClient extends ApiClient
{
    protected function terminate($exitStatus)
    {
        throw new RuntimeException('Kubernetes API request failed');
    }

    /**
     * Confirm that this pod is the only intended replica and has the only
     * existing data PVC of its StatefulSet. Scaled-down replicas keep their
     * claims, so an empty peer pod list alone is not sufficient.
     */
    public function isOnlyDataReplica(array $pod, string $hostname): bool
    {
        if (($pod['metadata']['name'] ?? null) !== $hostname
            || isset($pod['metadata']['deletionTimestamp'])
        ) {
            return false;
        }

        $owner = null;
        foreach ($pod['metadata']['ownerReferences'] ?? [] as $reference) {
            if (($reference['controller'] ?? false) === true
                && ($reference['kind'] ?? '') === 'StatefulSet'
                && ($reference['apiVersion'] ?? '') === 'apps/v1'
            ) {
                $owner = $reference;
                break;
            }
        }
        if (empty($owner['name']) || empty($owner['uid']) || $hostname !== $owner['name'].'-0') {
            return false;
        }

        $claimName = 'data-'.$hostname;
        $hasDataClaim = false;
        foreach ($pod['spec']['volumes'] ?? [] as $volume) {
            if (($volume['name'] ?? '') === 'data'
                && ($volume['persistentVolumeClaim']['claimName'] ?? '') === $claimName
            ) {
                $hasDataClaim = true;
                break;
            }
        }
        if ( ! $hasDataClaim) {
            return false;
        }

        $statefulSet = $this->readNamespacedResource('apis/apps/v1', 'statefulsets/'.rawurlencode($owner['name']));
        if (($statefulSet['metadata']['uid'] ?? null) !== $owner['uid']
            || isset($statefulSet['metadata']['deletionTimestamp'])
            || ($statefulSet['spec']['replicas'] ?? null) !== 1
        ) {
            return false;
        }

        // Do not filter by labels: older or manually restored PVCs may have
        // different labels. StatefulSet claim names identify replica storage.
        $list = $this->readNamespacedResource('api/v1', 'persistentvolumeclaims');
        if ( ! is_array($list['items'] ?? null) || ! empty($list['metadata']['continue'])) {
            return false;
        }
        $pattern = '/^'.preg_quote('data-'.$owner['name'].'-', '/').'[0-9]+$/D';
        $hasOwnClaim = false;
        foreach ($list['items'] as $claim) {
            $name = $claim['metadata']['name'] ?? null;
            if ( ! is_string($name)) {
                return false;
            }
            if (preg_match($pattern, $name) !== 1) {
                continue;
            }
            if ($name !== $claimName
                || isset($claim['metadata']['deletionTimestamp'])
                || ($claim['status']['phase'] ?? '') !== 'Bound'
            ) {
                return false;
            }
            $hasOwnClaim = true;
        }

        return $hasOwnClaim;
    }

    private function readNamespacedResource(string $apiVersion, string $resource): array
    {
        // The library's generic get() does not supply service-account credentials.
        // Reuse its HTTP client and the mounted Kubernetes credentials.
        $namespace = trim((string)$this->getNamespace());
        $token = trim((string)$this->getBearer());
        if ($namespace === '' || $token === '') {
            throw new RuntimeException('missing Kubernetes service account credentials');
        }
        $url = 'https://kubernetes.default.svc/'.$apiVersion.'/namespaces/'.rawurlencode($namespace).'/'.$resource;
        $response = $this->httpClient->request('GET', $url, [
            'verify' => '/var/run/secrets/kubernetes.io/serviceaccount/ca.crt',
            'headers' => ['Authorization' => 'Bearer '.$token, 'Accept' => 'application/json'],
            'connect_timeout' => 3,
            'timeout' => 5,
        ]);

        return json_decode($response->getBody()->getContents(), true, 512, JSON_THROW_ON_ERROR);
    }
}

/** Whether the manticore container of the pod passes its readiness probe (synced in a primary cluster) */
function isManticoreReady(array $pod): bool
{
    foreach ($pod['status']['containerStatuses'] ?? [] as $container) {
        $name = $container['name'] ?? '';
        if ($name === 'manticore' || substr($name, -strlen('-manticore')) === '-manticore') {
            return ($container['ready'] ?? false) === true;
        }
    }

    return false;
}

/** Galera marks the node that left the cluster last (so has the newest data) with safe_to_bootstrap: 1 */
function isSafeToBootstrap(): bool
{
    return is_readable(GRASTATE)
        && preg_match('/^safe_to_bootstrap:\s*1\s*$/m', (string)file_get_contents(GRASTATE)) === 1;
}

/**
 * Probe current pod DNS rather than saved IPs, including NotReady peers. Only clear the saved
 * list when the Galera marker or the verified singleton allows a bootstrap (see HowItWorks.md).
 */
function refreshClusterNodes(
    ManticoreStreamsJson $manticoreJson,
    StreamsApiClient $api,
    array $labels,
    string $hostname,
    $hostAppend,
    $port,
    $pipeline,
    $notification
): void {
    // The library supplies a synthetic existing-cluster configuration in DEV,
    // even on the first start when grastate.dat does not exist. Preserve the
    // standalone startup path; the Kubernetes safety checks do not apply here.
    if (defined('DEV') && DEV === true) {
        if (is_writable(GRASTATE)) {
            $grastate = (string)file_get_contents(GRASTATE);
            file_put_contents(GRASTATE,
                preg_replace('/^safe_to_bootstrap:\\s*0\\s*$/m', 'safe_to_bootstrap: 1', $grastate));
        }
        $manticoreJson->setClusterNodes([]);

        return;
    }

    $notified = false;
    while (true) {
        $pods         = [];
        $ownPod       = null;
        $ownSubdomain = null;
        try {
            $list = $api->getManticorePods($labels);
            if ( ! isset($list['items'])) {
                throw new RuntimeException('no pod list in the response');
            }
            foreach ($list['items'] as $pod) {
                $name = $pod['metadata']['name'] ?? '';
                if ($name === $hostname) {
                    $ownPod = $pod;
                    $ownSubdomain = $pod['spec']['subdomain'] ?? null;
                } elseif ($name !== '') {
                    $pods[$name] = $pod;
                }
            }
        } catch (Throwable $exception) {
            Analog::log("Can't list pods: ".$exception->getMessage());
            waitBeforeBootstrap("can't list the pods of the cluster", $hostname, $pipeline, $notification, $notified);
            continue;
        }

        $nodes = [];
        foreach ($pods as $name => $pod) {
            $subdomain = $pod['spec']['subdomain'] ?? null;
            // Orphaned pods can still use the old Service during the rolling migration.
            $suffix = $ownSubdomain !== null && $subdomain !== null && $subdomain !== $ownSubdomain
                ? preg_replace('/^\.[^.]+/', '.'.$subdomain, $hostAppend) : $hostAppend;
            $nodes[] = $name.$suffix.':9312';
        }
        $socketTimeout = ini_set('default_socket_timeout', '2');
        try {
            $alive = $manticoreJson->findAvailableNodes($nodes, $port, $pipeline, 1);
        } finally {
            ini_set('default_socket_timeout', $socketTimeout);
        }
        Analog::log("Live cluster nodes: ".json_encode($alive));
        if ($alive !== []) {
            $manticoreJson->setClusterNodes($alive);
            clearBootstrapWait();

            return;
        }

        $readyPeers = array_keys(array_filter($pods, 'isManticoreReady'));
        if ($readyPeers !== []) {
            waitBeforeBootstrap('pods '.implode(', ', $readyPeers).' are ready (in a primary cluster) but not reachable',
                $hostname, $pipeline, $notification, $notified);
            continue;
        }

        if (isSafeToBootstrap()) {
            Analog::log("No live cluster node; this node left the cluster last (safe_to_bootstrap: 1): start the cluster");
            $notification->sendMessage('Node '.$hostname.' starts cluster '.$pipeline
                .': no other node is alive and this node left the cluster last');
            break;
        }

        if ($pods === []) {
            try {
                $onlyReplica = $ownPod !== null && $api->isOnlyDataReplica($ownPod, $hostname);
            } catch (Throwable $exception) {
                // An API failure cannot establish that no other replica has data.
                waitBeforeBootstrap("can't verify the StatefulSet and its data PVCs", $hostname, $pipeline,
                    $notification, $notified);
                continue;
            }

            if ($onlyReplica && is_writable(GRASTATE)) {
                $grastate = (string)file_get_contents(GRASTATE);
                $updated = preg_replace('/^safe_to_bootstrap:\s*0\s*$/m', 'safe_to_bootstrap: 1', $grastate, -1, $count);
                if ($count === 1 && file_put_contents(GRASTATE, $updated) !== false && isSafeToBootstrap()) {
                    Analog::log("The only data replica of the cluster: start the cluster from local data (safe_to_bootstrap: 1)");
                    break;
                }
            }
        }

        $reason = $pods === []
            ? 'cannot confirm that this is the only data replica (other replica PVCs may exist)'
            : 'pods '.implode(', ', array_keys($pods)).' exist';
        waitBeforeBootstrap('this node may have stale data (safe_to_bootstrap: 0); '.$reason
            .'; the node that left the cluster last starts it. If all nodes stopped at once, set'
            .' safe_to_bootstrap: 1 in '.GRASTATE.' on the node with the newest data',
            $hostname, $pipeline, $notification, $notified);
    }

    $manticoreJson->setClusterNodes([]);
    clearBootstrapWait();
}


function waitBeforeBootstrap(string $reason, string $hostname, $pipeline, $notification, bool &$notified): void
{
    file_put_contents(BOOTSTRAP_WAIT, (string)getmypid());
    Analog::log("No live cluster node found, but $reason: don't start the cluster from local data, check again");
    if ( ! $notified) {
        $notification->sendMessage('Node '.$hostname.' of '.$pipeline.' waits: no live cluster node found, but '
            .$reason);
        $notified = true;
    }
    sleep(5);
}

function clearBootstrapWait(): void
{
    if (is_file(BOOTSTRAP_WAIT) && file_get_contents(BOOTSTRAP_WAIT) === (string)getmypid()) {
        unlink(BOOTSTRAP_WAIT);
    }
}

if ( ! empty($telegramChatId) && ! empty($telegramToken)) {
    $notification = new Telegram($telegramChatId, $telegramToken);
} else {
    $notification = new NotificationStub();
}

$api           = new StreamsApiClient();
$resources     = new Resources($api, $labels, $notification);
$manticoreJson = new ManticoreStreamsJson($clusterName, $notification);


$replica  = $resources->getCurrentReplica();
$hostname = gethostname();

Analog::log("Replica: $replica");
if ($replica === 0) {
    if ($manticoreJson->hasCluster()) {
        Analog::log("Has cluster");
        refreshClusterNodes($manticoreJson, $api, $labels, $hostname, $hostAppend, $port, $pipeline, $notification);
        Analog::log("Checked nodes availability ".json_encode($manticoreJson->getConf()));
        $manticoreJson->startManticore();
        Analog::log("Start manticore");
        $manticoreConnection = new ManticoreStreamsConnector('localhost', $port, $pipeline, -1);
        $manticoreConnection->setMaxAttempts(60);
        $manticoreConnection->setFields($fields);

        if ($manticoreConnection->connectAndCreate()) {
            runAlter($needAlter);
            Analog::log("Replication connection success");
            exit(0);
        }

        $notification->sendMessage('Error #1 in zero  node ('.$hostname.'). Can\'t create cluster cause '
            .$manticoreConnection->getConnectionError());
    } else {
        Analog::log("No cluster");
        $manticoreJson->startManticore();
        Analog::log("Start manticore");
        $manticoreConnection = new ManticoreStreamsConnector('localhost', $port, $pipeline, -1);
        $manticoreConnection->setMaxAttempts(60);
        $manticoreConnection->setFields($fields);

        if ($manticoreConnection->isTableExist('pq')) {
            Analog::log('Table exists');
            if ($manticoreConnection->createCluster()
                && $manticoreConnection->addTableToCluster('pq')
                && $manticoreConnection->addTableToCluster('tests')
            ) {
                runAlter($needAlter);
                Analog::log("Replication connection success");
                exit(0);
            }
            $notification->sendMessage('Error #2 in zero node ('.$hostname.'). Can\'t create cluster cause '
                .$manticoreConnection->getConnectionError());
        } else {
            Analog::log('Table not exists');
            $nodes = $resources->getPodsHostnames();
            Analog::log("Get pods hostname: ".json_encode($nodes));

            if ($nodes !== [] && $nodes !== [gethostname()]) {
                foreach ($nodes as $node) {
                    // Skip current node
                    if ($node === $hostname) {
                        continue;
                    }

                    try {
                        $remoteNodeConnection = new ManticoreStreamsConnector($node.$hostAppend, $port, $pipeline, 5);
                        if ( ! $remoteNodeConnection->checkClusterName()) {
                            $notification->sendMessage("Cluster name mismatch at $node\n");
                            Analog::log("Cluster name mismatch at $node");
                            continue;
                        }

                        if ($manticoreConnection->joinCluster($node.$hostAppend)) {
                            runAlter($needAlter);
                            Analog::log("Replication connection success");
                            exit(0);
                        }

                        $notification->sendMessage('Error #3 in zero node ('.$hostname.'). Cant join to '.$node.' Cause '
                            .$manticoreConnection->getConnectionError());
                    } catch (RuntimeException $exception) {
                        $notification->sendMessage('Error #4 in zero node ('.$hostname.'). Join at '.$node.' RuntimeException  '
                            .$exception->getMessage());
                    }
                }

                $notification->sendMessage('Error #5 in zero node ('.$hostname.'). Here no any available nodes to join. Nodes:'
                    .json_encode($nodes));
            } elseif ($manticoreConnection->connectAndCreate()) {
                runAlter($needAlter);
                Analog::log("Replication connection success");
                exit(0);
            }
        }
    }

    $notification->sendMessage('Error #6 in zero node ('.$hostname.'). Create or join error: '.$manticoreConnection->getConnectionError());
    exit(1);
} else {
    $zeroReplicaName = $resources->getMinReplicaName();

    if ($manticoreJson->hasCluster()) {
        Analog::log("Has cluster");
        refreshClusterNodes($manticoreJson, $api, $labels, $hostname, $hostAppend, $port, $pipeline, $notification);
        Analog::log("Checked nodes availability ".json_encode($manticoreJson->getConf()));
        $manticoreJson->startManticore();
        Analog::log("Start manticore");

        $manticoreConnection = new ManticoreStreamsConnector('localhost', $port, $pipeline, -1);
        $manticoreConnection->setMaxAttempts(60);

        if ($manticoreConnection->checkClusterName()) {
            runAlter($needAlter);
            Analog::log("Replication connection success");
            exit(0);
        } else {
            $zeroNodeConnection = new ManticoreStreamsConnector($zeroReplicaName.$hostAppend, $port, $pipeline, -1);

            if ($zeroNodeConnection->isClusterPrimary()) {
                Analog::log("Cluster at $zeroReplicaName in primary state");

                if ($manticoreConnection->joinCluster($zeroReplicaName.$hostAppend)) {
                    runAlter($needAlter);
                    Analog::log("Replication connection success");
                    exit(0);
                }

                $notification->sendMessage('Error #7 in node ('.$hostname.'). Can\'t join cluster to '
                    .$manticoreConnection->getConnectionError());
            } else {
                Analog::log("Cluster at $zeroReplicaName in NOT primary state");
                $zeroNodeConnection->setMaxAttempts(60);
                $zeroNodeConnection->restoreCluster();
                Analog::log("Restore cluster at $zeroReplicaName");

                if ($manticoreConnection->joinCluster($zeroReplicaName.$hostAppend)) {
                    Analog::log("Run alter");
                    runAlter($needAlter);
                    Analog::log("Replication connection success");
                    exit(0);
                }

                $notification->sendMessage('Error #8 in node ('.$hostname.'). Can\'t join cluster to '
                    .$manticoreConnection->getConnectionError());
            }
        }
    } else {
        Analog::log("No cluster");
        $manticoreJson->startManticore();
        Analog::log("Start manticore");
        $manticoreConnection = new ManticoreStreamsConnector('localhost', $port, $pipeline, -1);


        Analog::log("Join to $zeroReplicaName$hostAppend");
        if ($manticoreConnection->joinCluster($zeroReplicaName.$hostAppend)) {
            Analog::log("Run alter");
            runAlter($needAlter);
            Analog::log("Replication connection success");
            exit(0);
        }

        $notification->sendMessage('Error #8 in node ('.$hostname.'). Can\'t join cluster to '.$manticoreConnection->getConnectionError());
    }

    $notification->sendMessage('Error #9 in node ('.$hostname.'). Create or join error '.$manticoreConnection->getConnectionError());
    exit(1);
}
?>
