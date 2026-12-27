import logging
import os
import subprocess
import tempfile
import time
from pathlib import Path

import urllib3
from kubernetes import client, config
from slow_pod_diagnostics import (
    SlowContainerCreatingDiagnostics,
    container_creating_pod_identities,
)

urllib3.disable_warnings(urllib3.exceptions.InsecureRequestWarning)

logging.basicConfig(
    level=logging.INFO, format='%(asctime)s - %(levelname)s - %(message)s'
)

namespace = 'kubeflow'

config.load_kube_config()
v1 = client.CoreV1Api()

slow_container_creating_diagnostics = SlowContainerCreatingDiagnostics(
    output=lambda message: logging.warning('%s', message)
)


def log_pods():
    pods = v1.list_namespaced_pod(namespace=namespace)

    for pod in pods.items:
        try:
            logging.info(
                f'---- Pod {namespace}/{pod.metadata.name} logs ----\n'
                + v1.read_namespaced_pod_log(pod.metadata.name, namespace)
            )
        except client.exceptions.ApiException:
            continue


def preserve_restart_log(
    directory: str, pod_name: str, status: client.V1ContainerStatus
) -> None:
    # A later restart replaces Kubernetes' previous log, even on a deploy retry.
    if (
        status.name not in ('mysql', 'ml-pipeline-api-server')
        or not status.restart_count
    ):
        return
    path = Path(directory) / f'{pod_name}-previous.log'
    try:
        if path.exists():
            return
        previous = v1.read_namespaced_pod_log(
            pod_name,
            namespace,
            container=status.name,
            previous=True,
            tail_lines=150,
            _request_timeout=3,
        )
        if previous:
            path.parent.mkdir(parents=True, exist_ok=True)
            # Publish only a complete log so a failed write can be retried.
            with tempfile.TemporaryDirectory(dir=path.parent) as staging:
                pending = Path(staging) / path.name
                pending.write_text(previous)
                pending.replace(path)
    except (
        client.exceptions.ApiException,
        urllib3.exceptions.HTTPError,
        UnicodeError,
        OSError,
    ) as error:
        logging.warning(
            'Could not save previous log for %s (%s)',
            pod_name,
            type(error).__name__,
        )


def get_pod_statuses():
    pods = v1.list_namespaced_pod(namespace=namespace)
    statuses = {}
    observed_pods = []
    diagnostics = os.environ.get('KFP_MIGRATION_DIAGNOSTICS')
    for pod in pods.items:
        pod_name = pod.metadata.name
        labels = pod.metadata.labels or {}
        is_workflow_agent = (
            labels.get('workflows.argoproj.io/component') == 'agent'
        )
        if not ('system' in pod_name or is_workflow_agent):
            observed_pods.append(pod)
            pod_status = pod.status.phase
            container_statuses = pod.status.container_statuses or []
            init_container_statuses = pod.status.init_container_statuses or []
            ready = 0
            total = 0
            waiting_messages = []
            for status in container_statuses:
                total += 1
                if diagnostics:
                    preserve_restart_log(diagnostics, pod_name, status)
                if status.ready:
                    ready += 1
            for status in init_container_statuses + container_statuses:
                if status.state.waiting is not None:
                    if status.state.waiting.message is not None:
                        waiting_messages.append(
                            f'Waiting on Container: {status.name} - {status.state.waiting.reason}: {status.state.waiting.message}'
                        )
                    else:
                        waiting_messages.append(
                            f'Waiting on Container: {status.name} - {status.state.waiting.reason}'
                        )
            statuses[pod_name] = (pod_status, ready, total, waiting_messages)
    return statuses, container_creating_pod_identities(observed_pods)


def all_pods_ready(statuses):

    def is_pod_ready(pod_status, ready, total):
        # Jobs/CronJobs are ready when they succeed
        if pod_status == 'Succeeded':
            return True
        # Regular pods are ready when running and all containers are ready
        if pod_status == 'Running' and ready == total:
            return True
        return False

    return all(
        is_pod_ready(pod_status, ready, total)
        for _, (pod_status, ready, total, _) in statuses.items()
    )


def print_get_pods():
    try:
        result = subprocess.run(
            ['kubectl', 'get', 'pods', '-n', 'kubeflow'],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            check=True,
        )
        return result.stdout
    except subprocess.CalledProcessError as e:
        print(f'An error occurred while running kubectl get pods: {e.stderr}')


def check_pods(calm_time=10, timeout=900, retries_after_ready=5):
    start_time = time.time()
    stable_count = 0
    previous_statuses = {}

    while time.time() - start_time < timeout:
        current_statuses, container_creating_pods = get_pod_statuses()
        slow_container_creating_diagnostics.observe(
            namespace, container_creating_pods
        )

        logging.info('Checking pod statuses...')
        for pod_name, (
            pod_status,
            ready,
            total,
            waiting_messages,
        ) in current_statuses.items():
            logging.info(
                f'Pod {pod_name} - Status: {pod_status}, Ready: {ready}/{total}'
            )
            for waiting_msg in waiting_messages:
                logging.info(waiting_msg)

        if current_statuses == previous_statuses:
            if all_pods_ready(current_statuses):
                stable_count += 1
                if stable_count >= retries_after_ready:
                    logging.info('All pods are calm and fully ready.')
                    break
                else:
                    logging.info(
                        f'Pods are calm but have only been stable for {stable_count}/{retries_after_ready} retries.'
                    )
            else:
                stable_count = 0
        else:
            stable_count = 0

        previous_statuses = current_statuses
        pods = print_get_pods()
        logging.info(
            f'Pods are still stabilizing. Retrying in {calm_time} seconds...\n{pods}'
        )
        time.sleep(calm_time)
    else:
        log_pods()

        raise Exception('Pods did not stabilize within the timeout period.')

    logging.info('Final pod statuses:')
    for pod_name, (pod_status, ready, total, _) in previous_statuses.items():
        if pod_status == 'Succeeded':
            logging.info(f'Pod {pod_name} completed successfully (Job/CronJob)')
        elif pod_status == 'Running' and ready == total:
            logging.info(f'Pod {pod_name} is fully ready ({ready}/{total})')
        else:
            logging.info(
                f'Pod {pod_name} is not ready (Status: {pod_status}, Ready: {ready}/{total})'
            )


if __name__ == '__main__':
    check_pods()
