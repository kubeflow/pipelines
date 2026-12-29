// Copyright 2026 The Kubeflow Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
// http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

'use strict';

const {createHash} = require('node:crypto');
const {workflowAttempts, publishedAttempts} = require('./ci_workflow_attempts');
const {recoverPRGate} = require('./merge_queue_pr_gate_recovery');
const {invalidRunMetadata} = require('./ci_expected_workflows');
const {QUEUE_BRANCHES, loadPolicy, discoveryPolicy, queueEnabled, requireQueueRule} = require('./merge_queue_policy');
const {checkDependencyConflict} = require('./queue_dependency_conflicts');
const {publishAdmissionStatus, unresolvedConversations, enqueueBlocker, WORKFLOW_PERMISSION_BLOCKER} = require('./merge_queue_admission_status');
const {retryPolicy, BACKOFF, MINUTE} = require('./merge_queue_retry');
const SHA = /^[0-9a-f]{40}$/;
const INCOMPLETE_PR = 'Incomplete or mismatched PR identity';
const WAITING_FOR_CI = 'Waiting for current-head CI or eligible queue retry.';
const WORKFLOW_PERMISSION_CONTEXT = 'queue-admission-workflow-blocker';
const queueQuery = includeReview => `query($owner:String!, $repo:String!, $branch:String!, $ref:String!${includeReview ? ', $number:Int!' : ''}) {
  repository(owner:$owner, name:$repo) {
    nameWithOwner
    ${includeReview ? `review: pullRequest(number:$number) {
      id headRefOid baseRefName reviewDecision
      commits(last:1) { nodes { commit { __typename oid status {
        context(name:"merge-queue-admission") { context state description targetUrl }
        gate: context(name:"ci-passed") { state }
        blocker: context(name:"${WORKFLOW_PERMISSION_CONTEXT}") {
          context state description createdAt targetUrl creator { __typename login }
        }
      } } } }
    }` : ''}
    baseRef: ref(qualifiedName:$ref) { target { oid } }
    mergeQueue(branch:$branch) {
      entries(first:100) { totalCount pageInfo { hasNextPage } nodes {
        id position headCommit { oid } baseCommit { oid }
        pullRequest { number headRefOid baseRefName }
      } }
    }
  }
}`;

function policyReason(pr, repository, branch) {
  if (!pr || pr.base?.repo?.full_name !== repository || pr.base.ref !== branch ||
      !QUEUE_BRANCHES.includes(branch) || !SHA.test(pr.head?.sha || '') ||
      typeof pr.node_id !== 'string' || !pr.node_id || !Array.isArray(pr.labels) ||
      pr.labels.some(label => typeof label?.name !== 'string' || !label.name) ||
      typeof pr.draft !== 'boolean' || typeof pr.merged !== 'boolean' ||
      typeof pr.user?.login !== 'string' || !pr.user.login || !['User', 'Bot'].includes(pr.user.type)) {
    return INCOMPLETE_PR;
  }
  if (pr.state !== 'open' || pr.merged === true || pr.draft) return 'PR is closed or draft';
  const labels = new Set(pr.labels.map(label => label.name));
  if ([...labels].some(label => label === 'do-not-merge' || label.startsWith('do-not-merge/') ||
      ['needs-rebase', 'needs-ok-to-test'].includes(label))) return 'PR has a merge hold';
  // Match the verified Dependabot identity on every explicitly enabled queue.
  if (pr.user?.login === 'dependabot[bot]' && pr.user.type === 'Bot') return null;
  if (!labels.has('lgtm') || !labels.has('approved')) return 'Prow lgtm and approved are required';
  return null;
}

function snapshot(pr) {
  return JSON.stringify([pr.node_id, pr.number, pr.state, pr.draft, pr.merged,
    pr.head?.sha, pr.base?.ref, pr.base?.repo?.full_name, pr.user?.login, pr.user?.type,
    pr.labels?.map(label => label.name).sort()]);
}

async function readPR(github, context, number) {
  const {data} = await github.rest.pulls.get({...context.repo, pull_number: number});
  if (data.number !== number) throw new Error('PR response number mismatch');
  return data;
}

async function readQueue(github, context, branch) {
  return (await readQueueSnapshot(github, context, branch)).entries;
}

class UnsettledQueuePositions extends Error {}

// A merge can leave a complete set of members with their old positions.
// Retry only side-effect-free reads, never an admission or a dispatch.
async function stableSnapshot(read) {
  for (const delay of [250, 750]) {
    try {
      return await read();
    } catch (error) {
      if (!(error instanceof UnsettledQueuePositions)) throw error;
      await new Promise(resolve => setTimeout(resolve, delay));
    }
  }
  return read();
}

function readQueueSnapshot(github, context, branch, number) {
  return stableSnapshot(() => fetchQueueSnapshot(github, context, branch, number));
}

async function fetchQueueSnapshot(github, context, branch, number) {
  const variables = {...context.repo, branch, ref: `refs/heads/${branch}`};
  let response;
  try {
    response = await github.graphql(queueQuery(number !== undefined), {
      ...variables, ...(number === undefined ? {} : {number}),
    });
    if (response?.errors !== undefined) {
      throw Object.assign(new Error('Incomplete merge queue membership'), {errors: response.errors});
    }
  } catch (error) {
    // An optional PR-field error can null the whole response. Recover using
    // queue-only evidence; never ignore a membership, transport or mixed error.
    if (number === undefined || !Array.isArray(error.errors) || !error.errors.length ||
        !error.errors.every(item => item?.path?.[0] === 'repository' && item.path[1] === 'review')) throw error;
    response = await github.graphql(queueQuery(false), variables);
  }
  return {base: response?.repository?.baseRef?.target?.oid, entries: queueEntries(response, context, branch),
    review: response?.repository?.review};
}

function changesRequested(pr, review) {
  return review?.reviewDecision === 'CHANGES_REQUESTED' && review.id === pr.node_id &&
    review.baseRefName === pr.base.ref && review.headRefOid === pr.head.sha;
}

function queueEntries(response, context, branch) {
  const repo = response?.repository;
  const entries = repo?.mergeQueue?.entries;
  if (response?.errors !== undefined || repo?.nameWithOwner !== `${context.repo.owner}/${context.repo.repo}` ||
      !entries || !Array.isArray(entries.nodes) || !Number.isSafeInteger(entries.totalCount) ||
      entries.totalCount !== entries.nodes.length || entries.totalCount > 100 ||
      entries.pageInfo?.hasNextPage !== false) throw new Error('Incomplete merge queue membership');
  const firstPosition = entries.nodes[0]?.position ?? 1;
  const ids = new Set(), numbers = new Set();
  for (const entry of entries.nodes) {
    if (typeof entry?.id !== 'string' || !entry.id || ids.has(entry.id) ||
        !Number.isSafeInteger(entry.position) || entry.position < 0 || !Number.isSafeInteger(entry.pullRequest?.number) ||
        entry.pullRequest.number <= 0 || numbers.has(entry.pullRequest.number) ||
        entry.pullRequest.baseRefName !== branch || !SHA.test(entry.pullRequest.headRefOid || '') ||
        (entry.headCommit !== null && !SHA.test(entry.headCommit?.oid || '')) ||
        (entry.baseCommit !== null && !SHA.test(entry.baseCommit?.oid || ''))) {
      throw new Error('Invalid or reordered merge queue membership');
    }
    ids.add(entry.id);
    numbers.add(entry.pullRequest.number);
  }
  if (![0, 1].includes(firstPosition) ||
      entries.nodes.some((entry, index) => entry.position !== index + firstPosition)) {
    throw new UnsettledQueuePositions('Incomplete merge queue positions');
  }
  return entries.nodes;
}

async function readQueuePRs(github, context, entries, includeDiagnostics = false) {
  if (!entries.length) return [];
  // One fresh snapshot per validation boundary, not one REST request per PR.
  // Numbers were validated by readQueue before interpolation into field aliases.
  const fields = entries.map(entry => `pr${entry.pullRequest.number}: pullRequest(number:${entry.pullRequest.number}) {
    id number state isDraft merged headRefOid baseRefName
    baseRepository { nameWithOwner }
    author { __typename login }
    labels(first:100) { totalCount pageInfo { hasNextPage } nodes { name } }
  }`);
  // Read diagnostics from the upstream repository at the queued SHA, including
  // for fork PRs. Only scheduled sweeps consume them, never admission or dispatch.
  if (includeDiagnostics) {
    for (const {pullRequest: pr} of entries) {
      fields.push(`diagnostic${pr.number}: object(oid:"${pr.headRefOid}") {
        __typename ... on Commit { oid status {
          context(name:"merge-queue-admission") { context state description targetUrl }
        } }
      }`);
    }
  }
  let response;
  try {
    response = await github.graphql(`query QueuePolicies($owner:String!, $repo:String!) {
      repository(owner:$owner, name:$repo) { nameWithOwner ${fields.join('\n')} }
    }`, context.repo);
    if (response?.errors !== undefined) throw new Error('Incomplete queue policy snapshot');
  } catch (error) {
    // An optional status field can fail even when policy data is available.
    if (includeDiagnostics) return readQueuePRs(github, context, entries);
    throw error;
  }
  const repo = response?.repository;
  if (repo?.nameWithOwner !== `${context.repo.owner}/${context.repo.repo}`) {
    throw new Error('Incomplete queue policy snapshot');
  }
  return entries.map(entry => {
    const pr = queuePR(repo[`pr${entry.pullRequest.number}`], entry);
    if (includeDiagnostics) pr.queuedDiagnostic = repo[`diagnostic${pr.number}`];
    return pr;
  });
}

function queuePR(pr, entry) {
  const labels = pr?.labels;
  if (pr?.number !== entry.pullRequest.number ||
      !labels || !Array.isArray(labels.nodes) || labels.nodes.length > 100 ||
      labels.totalCount !== labels.nodes.length || labels.pageInfo?.hasNextPage !== false ||
      !['OPEN', 'CLOSED', 'MERGED'].includes(pr.state)) {
    throw new Error('Incomplete queue PR policy');
  }
  const type = pr.author?.__typename;
  const login = type === 'Bot' && pr.author.login && !pr.author.login.endsWith('[bot]') ?
    `${pr.author.login}[bot]` : pr.author?.login;
  return {node_id: pr.id, number: pr.number, state: pr.state.toLowerCase(),
    draft: pr.isDraft, merged: pr.merged, head: {sha: pr.headRefOid},
    base: {ref: pr.baseRefName, repo: {full_name: pr.baseRepository?.nameWithOwner}},
    user: {login, type}, labels: labels.nodes};
}

async function inspectQueue({github, context, group, root}) {
  if (!await queueEnabled({github, context, branch: group.baseRef, root})) return null;
  const entries = candidatePrefix(await readQueue(github, context, group.baseRef), group.head);
  const policies = await readQueuePRs(github, context, entries);
  return queueFingerprint(entries, policies, context, group);
}

// Only candidate identity races can be reconsidered by scheduled recovery.
class MissingQueueCandidate extends Error {}

// A candidate contains its queue prefix. Later entries cannot affect its policy.
// Include every entry sharing the candidate SHA when GitHub batches members.
function candidatePrefix(entries, head) {
  const candidateIndex = entries.findLastIndex(entry => entry.headCommit?.oid === head);
  if (candidateIndex === -1) throw new MissingQueueCandidate('Candidate is not in the current merge queue');
  return entries.slice(0, candidateIndex + 1);
}

function queueFingerprint(entries, policies, context, group) {
  const members = [];
  for (const [index, entry] of entries.entries()) {
    const pr = policies[index];
    const reason = policyReason(pr, `${context.repo.owner}/${context.repo.repo}`, group.baseRef);
    if (reason || pr.head.sha !== entry.pullRequest.headRefOid) {
      throw new Error(`Queue PR #${entry.pullRequest.number}: ${reason || 'head changed'}`);
    }
    members.push([pr.node_id, pr.number, pr.head.sha, pr.base.ref, pr.base.repo.full_name]);
  }
  // Unrelated labels do not alter the candidate's validated identity.
  return JSON.stringify([entries, members]);
}

// Read all mutable dispatch identities together at each validation boundary.
// Each dispatch batch reads a fresh snapshot before and after its reservations.
function inspectDispatchSnapshot(options) {
  return stableSnapshot(() => fetchDispatchSnapshot(options));
}

async function fetchDispatchSnapshot({github, context, group, root}) {
  const configured = loadPolicy(root).enabled_branches;
  if (!QUEUE_BRANCHES.includes(group.baseRef) ||
      (!configured.includes(group.baseRef) &&
       !(configured.includes('~DEFAULT_BRANCH') && ['master', 'main'].includes(group.baseRef)))) return null;
  const response = await github.graphql(`query DispatchSnapshot(
    $owner:String!, $repo:String!, $branch:String!, $candidate:String!, $base:String!) {
    repository(owner:$owner, name:$repo) {
      nameWithOwner defaultBranchRef { name }
      candidateRef: ref(qualifiedName:$candidate) { target { __typename ... on Commit { oid } } }
      baseRef: ref(qualifiedName:$base) { target { __typename ... on Commit { oid } } }
      mergeQueue(branch:$branch) { entries(first:100) {
        totalCount pageInfo { hasNextPage } nodes {
          id position headCommit { oid } baseCommit { oid }
          pullRequest {
            id number state isDraft merged headRefOid baseRefName
            baseRepository { nameWithOwner } author { __typename login }
            labels(first:100) { totalCount pageInfo { hasNextPage } nodes { name } }
          }
        }
      } }
    }
  }`, {...context.repo, branch: group.baseRef,
    candidate: `refs/heads/${group.branch}`, base: `refs/heads/${group.baseRef}`});
  const repo = response?.repository;
  if (response?.errors !== undefined || repo?.nameWithOwner !== `${context.repo.owner}/${context.repo.repo}`) {
    throw new Error('Incomplete queue dispatch snapshot');
  }
  if (configured.includes('~DEFAULT_BRANCH')) {
    if (!['master', 'main'].includes(repo.defaultBranchRef?.name)) {
      throw new Error('Cannot resolve merge queue default branch to trusted master or main.');
    }
    if (!configured.includes(group.baseRef) && repo.defaultBranchRef.name !== group.baseRef) return null;
  }
  await requireQueueRule({github, context, branch: group.baseRef});
  const members = queueEntries(response, context, group.baseRef);
  const validRef = ref => ref?.target?.__typename === 'Commit' && SHA.test(ref.target.oid || '');
  if (validRef(repo.baseRef) && repo.candidateRef === null) {
    throw new MissingQueueCandidate('Incomplete queue dispatch ref identity');
  }
  if (!validRef(repo.baseRef) || !validRef(repo.candidateRef)) {
    throw new Error('Incomplete queue dispatch ref identity');
  }
  const rawEntries = candidatePrefix(members, group.head);
  const policies = rawEntries.map(entry => queuePR(entry.pullRequest, entry));
  // Keep the fingerprint identical to inspectQueue: policy fields are validated
  // but unrelated label edits and later eligible entries do not change it.
  const entries = rawEntries.map(entry => ({id: entry.id, position: entry.position,
    headCommit: entry.headCommit, baseCommit: entry.baseCommit,
    pullRequest: {number: entry.pullRequest.number, headRefOid: entry.pullRequest.headRefOid,
      baseRefName: entry.pullRequest.baseRefName}}));
  const policy = queueFingerprint(entries, policies, context, group);
  // Do not speculate past a gap while GitHub is rebuilding the queue.
  if (entries.some(entry => !entry.headCommit?.oid)) return null;
  return {head: repo.candidateRef.target.oid, base: repo.baseRef.target.oid, policy,
    speculative: entries[0].headCommit.oid !== group.head};
}

const WORKFLOW_PERMISSION_COOLDOWN_MS = 60 * 60 * 1000;

// Keep the receipt separate from the high-volume diagnostic context and from
// admission-attempt budgets. The status API binds it to the exact PR head.
function workflowPermissionReceipt(context, pr, base) {
  return {context: WORKFLOW_PERMISSION_CONTEXT, state: 'success',
    description: `Recorded workflow permission rejection for #${pr.number} on ${pr.base.ref} at ${base}.`,
    target_url: `https://github.com/${context.repo.owner}/${context.repo.repo}/pull/${pr.number}`};
}

function workflowPermissionCoolingDown(context, pr, base, review, now) {
  const commits = review?.commits?.nodes;
  if (!SHA.test(base || '') || review?.id !== pr.node_id || review.baseRefName !== pr.base.ref ||
      review.headRefOid !== pr.head.sha || !Array.isArray(commits) || commits.length !== 1 ||
      commits[0]?.commit?.oid !== pr.head.sha) return false;
  const status = commits[0].commit.status;
  const marker = status?.blocker;
  if (status?.gate?.state !== 'SUCCESS' || marker?.context !== WORKFLOW_PERMISSION_CONTEXT ||
      marker.state !== 'SUCCESS' || marker.creator?.__typename !== 'Bot' ||
      !['github-actions', 'github-actions[bot]'].includes(marker.creator.login)) return false;
  const receipt = workflowPermissionReceipt(context, pr, base);
  const elapsed = now() - Date.parse(marker.createdAt);
  return marker.description === receipt.description && marker.targetUrl === receipt.target_url &&
    elapsed >= 0 && elapsed < WORKFLOW_PERMISSION_COOLDOWN_MS;
}

async function latestQueueEvent(github, context, pr) {
  const response = await github.graphql(`query RetryRemoval($owner:String!, $repo:String!, $number:Int!) {
    repository(owner:$owner, name:$repo) { nameWithOwner pullRequest(number:$number) {
      number headRefOid baseRefName
      timelineItems(last:1, itemTypes:[ADDED_TO_MERGE_QUEUE_EVENT, REMOVED_FROM_MERGE_QUEUE_EVENT]) {
        nodes { __typename ... on RemovedFromMergeQueueEvent {
          id reason createdAt actor { __typename login } beforeCommit { oid }
        } }
      }
    } }
  }`, {...context.repo, number:pr.number});
  const current = response?.repository?.pullRequest;
  const events = current?.timelineItems?.nodes;
  if (response?.errors !== undefined ||
      response?.repository?.nameWithOwner !== `${context.repo.owner}/${context.repo.repo}` ||
      current?.number !== pr.number || current.headRefOid !== pr.head.sha ||
      current.baseRefName !== pr.base.ref || !Array.isArray(events) || events.length > 1) {
    throw new Error('Incomplete queue retry removal evidence');
  }
  return events[0];
}

function admissionReceipt(context, consumed, now, fingerprint) {
  const publishedAt = Date.parse(consumed.created_at);
  if (!Number.isFinite(publishedAt) || publishedAt > now()) return null;
  let admittedAt = publishedAt;
  let entryId;
  if (consumed.target_url) {
    // Status publication can follow GitHub's removal. Use the server's actual
    // enqueue time from this trusted, fingerprint-bound admission receipt.
    const prefix = `https://github.com/${context.repo.owner}/${context.repo.repo}/actions/runs/`;
    const marker = `#queue-admission-time=${fingerprint}:`;
    if (typeof consumed.target_url !== 'string' || consumed.creator?.type !== 'Bot' || consumed.creator.login !== 'github-actions[bot]' ||
        !consumed.target_url.startsWith(prefix)) return null;
    const [run, payload, ...extra] = consumed.target_url.slice(prefix.length).split(marker);
    if (!/^[1-9][0-9]*$/.test(run) || !payload || extra.length) return null;
    const [encodedTime, identity, ...unexpected] = payload.split(':');
    if (unexpected.length || (identity !== undefined && !/^[a-f0-9]{64}$/.test(identity))) return null;
    entryId = identity;
    try {
      const timestamp = decodeURIComponent(encodedTime);
      if (encodeURIComponent(timestamp) !== encodedTime) return null;
      admittedAt = Date.parse(timestamp);
    } catch { return null; }
    if (admittedAt > publishedAt) return null;
  }
  if (!Number.isFinite(admittedAt) || admittedAt > now()) return null;
  return {admittedAt, entryId};
}

async function retryRemoval(github, context, pr, consumed, now, fingerprint) {
  const receipt = admissionReceipt(context, consumed, now, fingerprint);
  if (!receipt) return null;
  const event = await latestQueueEvent(github, context, pr);
  if (!event || event.__typename !== 'RemovedFromMergeQueueEvent' || event.reason !== 'failed_checks') return null;
  const removedAt = Date.parse(event.createdAt);
  if (typeof event.id !== 'string' || !event.id || !SHA.test(event.beforeCommit?.oid || '') ||
      !Number.isFinite(removedAt) || removedAt < receipt.admittedAt || removedAt > now()) return null;
  return event;
}

function readStatuses(github, context, pr) {
  return github.paginate(github.rest.repos.listCommitStatusesForRef, {
    ...context.repo, ref: pr.head.sha, per_page: 100,
  });
}

async function admissionPassed(github, context, pr, {now = () => Date.now(), reservation, afterEnqueue = false, onFailure, statuses, notify = false, onPause} = {}) {
  statuses ??= await readStatuses(github, context, pr);
  const status = statuses.find(status => status.context === 'ci-passed');
  if (status?.state === 'failure' && onFailure) await onFailure({github, context, pr});
  const prefix = `Queue admission ${pr.base.ref} CI passed; base policy `;
  if (!(QUEUE_BRANCHES.includes(pr.base.ref) && status?.state === 'success' &&
    Number.isSafeInteger(status.id) && status.id > 0 && (status.description || '').startsWith(prefix) &&
    /^[0-9a-f]{64}\.$/.test((status.description || '').slice(prefix.length)))) return null;
  const runs = await github.paginate(github.rest.actions.listWorkflowRunsForRepo, {
    ...context.repo, event: 'pull_request', head_sha: pr.head.sha, per_page: 100,
  });
  if (!Array.isArray(runs) || !runs.length || runs.length >= 1000) {
    throw new Error('Incomplete admission workflow history');
  }
  const ids = new Set();
  for (const run of runs) {
    if (invalidRunMetadata(run) || run.event !== 'pull_request' ||
        run.head_sha !== pr.head.sha || ids.has(run.id)) {
      throw new Error('Invalid admission workflow attempt');
    }
    ids.add(run.id);
  }
  const fingerprint = workflowAttempts(runs, pr.head.sha);
  if (publishedAttempts(status, `${context.repo.owner}/${context.repo.repo}`) !== fingerprint) return null;
  const consumed = statuses.find(item => item.context === 'queue-admission-attempt');
  if (consumed?.description !== `Admission ${pr.base.ref}; CI attempts ${fingerprint}.`) {
    return {fingerprint};
  }
  const description = `Retry ${pr.base.ref}; CI attempts ${fingerprint}.`;
  const retry = statuses.find(item => item.context === 'queue-admission-retry' && item.description === description);
  const compensationEvent = item => {
    const prefix = `https://github.com/${context.repo.owner}/${context.repo.repo}/actions/runs/`;
    const marker = `#queue-retry-compensation=${consumed.id}:${fingerprint}:`;
    const url = item?.target_url;
    if (item?.context !== 'queue-admission-retry' || item.state !== 'error' ||
        item.creator?.type !== 'Bot' || item.creator.login !== 'github-actions[bot]' ||
        !Number.isSafeInteger(item.id) || item.id <= 0 ||
        !Number.isSafeInteger(consumed.id) || consumed.id <= 0 || typeof url !== 'string' ||
        !url.startsWith(prefix)) return null;
    const [run, encodedEvent, ...extra] = url.slice(prefix.length).split(marker);
    if (!/^[1-9][0-9]*$/.test(run) || !encodedEvent || extra.length) return null;
    try {
      const event = decodeURIComponent(encodedEvent);
      return encodeURIComponent(event) === encodedEvent ? event : null;
    } catch { return null; }
  };
  const stillCompensated = async item => {
    const expected = compensationEvent(item);
    if (!expected) return false;
    const latest = await latestQueueEvent(github, context, pr);
    return latest?.__typename === 'RemovedFromMergeQueueEvent' && latest.id === expected;
  };
  // A pending reservation alone never authorizes another attempt. Require
  // a later acknowledged enqueue from our writer, including for legacy receipts.
  const trusted = item => item.creator?.type === 'Bot' && item.creator.login === 'github-actions[bot]';
  const acknowledged = retry?.state === 'pending' && trusted(retry) && trusted(consumed) &&
    Number.isSafeInteger(retry.id) && Number.isSafeInteger(consumed.id) && consumed.id > retry.id;
  if (retry && (reservation || !acknowledged)) {
    // Only the unchanged, confirmed compensating removal releases a retry.
    // A later manual queue event invalidates this receipt even on the same head.
    if (await stillCompensated(retry)) {
      return {fingerprint, removal: compensationEvent(retry), compensation: retry.id};
    }
    // Only this invocation may finish its pending reservation. Lost responses
    // and failed cleanup keep the retry consumed.
    if (!reservation || retry.id !== reservation.id || retry.state !== 'pending' ||
        reservation.fingerprint !== fingerprint) return null;
    if (!afterEnqueue) {
      if (reservation.admission.compensation) {
        const receipt = statuses.find(item => item.id === reservation.admission.compensation &&
          item.description === description);
        if (!await stillCompensated(receipt)) return null;
      } else if ((await retryRemoval(github, context, pr, consumed, now, fingerprint))?.id !== reservation.admission.removal) return null;
    }
    return reservation.admission;
  }
  const stopped = `Queue retries stopped for ${pr.base.ref}; CI attempts ${fingerprint}.`;
  if (statuses.some(item => item.context === 'merge-queue-admission' && item.description === stopped)) return null;
  const event = await retryRemoval(github, context, pr, consumed, now, fingerprint);
  if (!event) return null;
  // A lost status response can cause two writes for one acknowledged enqueue.
  // Count legacy or unverifiable receipts individually to avoid granting extra retries.
  const admissions = new Set();
  for (const item of statuses) {
    if (item.context !== consumed.context || item.description !== consumed.description) continue;
    admissions.add(admissionReceipt(context, item, now, fingerprint)?.entryId ?? item);
  }
  const attempts = retry ? admissions.size - 1 : 0;
  if (retry && attempts < 1) return null;
  if (now() - Date.parse(event.createdAt) < (BACKOFF[attempts] || 0) * MINUTE) return null;
  // Cache only a negative decision. A new removal or CI fingerprint must
  // reclassify, and a retry always needs fresh candidate and peer evidence.
  const key = createHash('sha256').update(JSON.stringify([fingerprint, event.id])).digest('hex');
  const pausePrefix = 'Possible shared CI outage, retries paused until ';
  // Honor pauses written before the diagnostic changed.
  const prefixes = [pausePrefix, 'Shared CI outage paused retries until '];
  const pauseSuffix = ` (${key})`;
  const pause = statuses.find(item => item.context === 'merge-queue-admission' &&
    item.state === 'pending' && trusted(item) &&
    prefixes.some(prefix => item.description?.startsWith(prefix)) && item.description.endsWith(pauseSuffix));
  const cooldown = 15 * MINUTE;
  const matchedPrefix = prefixes.find(value => pause?.description.startsWith(value));
  const expiry = pause?.description.slice(matchedPrefix.length, -pauseSuffix.length);
  const remaining = Date.parse(expiry) - now();
  if (remaining > 0 && remaining <= cooldown) {
    onPause?.(pause.description);
    return null;
  }
  if (!await retryPolicy({github, context, pr, event, now, attempts, notify:notify && stopped,
    onPause: () => onPause?.(pausePrefix + new Date(now() + cooldown).toISOString() + pauseSuffix)})) return null;
  return {fingerprint, removal:event.id};
}

async function invalidateQueue(github, context, entries, number) {
  // Revoke only candidates containing the affected PR. If membership is unknown,
  // retain fail-closed invalidation rather than assuming an unaffected prefix.
  if (number !== undefined) {
    const index = entries.findIndex(entry => entry.pullRequest.number === number);
    if (index === -1) return; // Fresh membership confirms the target is absent.
    entries = entries.slice(index);
  }
  const heads = new Set(entries.map(entry => entry.headCommit?.oid).filter(Boolean));
  for (const sha of heads) {
    await github.rest.repos.createCommitStatus({...context.repo, sha,
      context: 'ci-passed', state: 'failure',
      description: 'Queue approval or hold policy changed; waiting for a rebuilt candidate.'});
  }
}

async function dequeue(github, pr) {
  await github.graphql(`mutation($id:ID!) {
    dequeuePullRequest(input:{id:$id}) { clientMutationId }
  }`, {id: pr.node_id});
}

async function reconcilePR({github, context, number, branch, root, core, now = () => Date.now(), onFailure,
  discovery, expectedHead, expectedRepo, expectedRef, conflictCheck = checkDependencyConflict, cache = new Map()}) {
  if (!await queueEnabled({github, context, branch, root, discovery})) return;
  const {review, ...initialQueue} = await readQueueSnapshot(github, context, branch, number);
  let entries = initialQueue.entries;
  const entry = entries.find(entry => entry.pullRequest.number === number);
  // Existing members can be invalidated or dequeued even on a failed PR read.
  if (entry && discovery && !await queueEnabled({github, context, branch, root})) return;
  let pr;
  let enqueueAttempted = false;
  let recordAcknowledgedAdmission;
  let enqueueConfirmed = false;
  const report = (description, state = 'pending', queuedDiagnostic) => pr?.base?.ref === branch &&
    publishAdmissionStatus({github, context, pr, core, description, state, queuedDiagnostic});
  try {
    pr = await readPR(github, context, number);
    if (expectedHead && (pr.head?.sha !== expectedHead ||
        (expectedRepo && pr.head?.repo?.full_name !== expectedRepo) ||
        (expectedRef && pr.head?.ref !== expectedRef))) return;
    const reason = policyReason(pr, `${context.repo.owner}/${context.repo.repo}`, branch);
    if (entry && (reason || entry.pullRequest.headRefOid !== pr.head.sha)) {
      await invalidateQueue(github, context, entries, number);
      await dequeue(github, pr);
      await report(reason || 'PR head changed; awaiting fresh admission.');
      return;
    }
    if (entry) {
      await report('Queued; awaiting merge-group checks.', 'success');
      return;
    }
    if (reason) {
      await report(reason);
      return;
    }
    const reviewBlocker = 'Waiting for changes requested in review to be addressed.';
    if (changesRequested(pr, review)) {
      await report(reviewBlocker);
      return;
    }
    // Reuse the initial snapshot before paging through the head's status history.
    // A missing or changed marker falls through to normal gate recovery.
    if (workflowPermissionCoolingDown(context, pr, initialQueue.base, review, now)) {
      await report(WORKFLOW_PERMISSION_BLOCKER, 'pending', review.commits.nodes[0].commit);
      return;
    }
    const recoverFailure = onFailure || (async ({pr: failedPR}) => {
      const beforeRecovery = snapshot(failedPR);
      await recoverPRGate({github, context, pr: failedPR, now,
        core: core || {info: () => {}}, revalidate: async () => {
          const current = await readPR(github, context, failedPR.number);
          if (snapshot(current) !== beforeRecovery ||
              policyReason(current, `${context.repo.owner}/${context.repo.repo}`, branch)) return false;
          const statuses = await readStatuses(github, context, failedPR);
          if (!Array.isArray(statuses) || statuses.length >= 1000) {
            throw new Error('Incomplete PR Gate recovery status evidence');
          }
          return statuses.find(status => status.context === 'ci-passed')?.state === 'failure' &&
            await queueEnabled({github, context, branch, root});
        }});
    });
    const statuses = await readStatuses(github, context, pr);
    let waiting = WAITING_FOR_CI;
    const admission = await admissionPassed(github, context, pr, {now, statuses, onFailure: recoverFailure,
      notify:true, onPause: description => { waiting = description; }});
    if (!admission) {
      await report(waiting);
      return;
    }
    const unresolved = await unresolvedConversations(github, context, pr);
    if (unresolved) {
      await report(`Waiting for ${unresolved} unresolved review conversation${unresolved === 1 ? '' : 's'}.`);
      return;
    }
    if (!SHA.test(initialQueue.base || '')) throw new Error('Missing live base for queue admission');
    const before = snapshot(pr);
    if (entries.length && await conflictCheck({github, context, pr, entries,
      base: initialQueue.base, core, cache, statuses})) {
      await report('Waiting for a conflicting dependency update earlier in the queue.');
      return;
    }
    pr = await readPR(github, context, number);
    if (snapshot(pr) !== before || JSON.stringify(await admissionPassed(github, context, pr, {now})) !== JSON.stringify(admission)) return;
    if (!await queueEnabled({github, context, branch, root})) return;
    // Manual queue changes can race even an empty queue. Compare the live base,
    // ordered membership and candidate SHAs before reserving a retry or enqueuing.
    const {review: currentReview, ...currentQueue} = await readQueueSnapshot(github, context, branch, number);
    if (JSON.stringify(currentQueue) !== JSON.stringify(initialQueue)) return;
    if (changesRequested(pr, currentReview)) {
      await report(reviewBlocker);
      return;
    }
    let reservation;
    if (admission.removal) {
      const {data} = await github.rest.repos.createCommitStatus({...context.repo, sha:pr.head.sha,
        context:'queue-admission-retry', state:'pending',
        description:`Retry ${branch}; CI attempts ${admission.fingerprint}.`});
      if (!Number.isSafeInteger(data?.id) || data.id <= 0) throw new Error('Invalid queue retry reservation response');
      reservation = {id:data.id, fingerprint:admission.fingerprint, admission};
      pr = await readPR(github, context, number);
      if (snapshot(pr) !== before || JSON.stringify(await admissionPassed(github, context, pr, {now, reservation})) !== JSON.stringify(admission) ||
          !await queueEnabled({github, context, branch, root})) return;
    }
    // No direct-merge or auto-merge fallback. GitHub enforces its other required
    // checks, including DCO, and atomically rejects a changed PR head.
    // GITHUB_TOKEN admission does not reliably trigger merge_group Actions runs;
    // merge_queue_dispatch supplies missing CI via the workflow_dispatch exception.
    await report('Awaiting queue admission.');
    enqueueAttempted = true;
    const enqueued = await github.graphql(`mutation($id:ID!, $head:GitObjectID!) {
      enqueuePullRequest(input:{pullRequestId:$id,expectedHeadOid:$head,jump:false}) {
        mergeQueueEntry { id enqueuedAt headCommit { oid } }
      }
    }`, {id: pr.node_id, head: pr.head.sha});
    if (typeof enqueued?.enqueuePullRequest?.mergeQueueEntry?.id !== 'string' ||
        !enqueued.enqueuePullRequest.mergeQueueEntry.id) {
      throw new Error('Incomplete enqueue response');
    }
    enqueueConfirmed = true;
    const enqueuedAt = enqueued?.enqueuePullRequest?.mergeQueueEntry?.enqueuedAt;
    const entryId = createHash('sha256').update(enqueued.enqueuePullRequest.mergeQueueEntry.id).digest('hex');
    const admissionTime = typeof enqueuedAt === 'string' && Number.isFinite(Date.parse(enqueuedAt)) ?
      `https://github.com/${context.repo.owner}/${context.repo.repo}/actions/runs/${context.runId}#queue-admission-time=${admission.fingerprint}:${encodeURIComponent(enqueuedAt)}:${entryId}` : undefined;
    let admissionRecorded = false;
    recordAcknowledgedAdmission = async () => {
      if (admissionRecorded) return;
      await github.rest.repos.createCommitStatus({...context.repo, sha: pr.head.sha,
        context: 'queue-admission-attempt', state: 'pending',
        description: `Admission ${branch}; CI attempts ${admission.fingerprint}.`,
        ...(admissionTime ? {target_url: admissionTime} : {})});
      admissionRecorded = true;
    };
    const after = await readPR(github, context, number);
    if (after.merged === true) return;
    const afterQueue = await readQueueSnapshot(github, context, branch);
    const admittedIndex = afterQueue.entries.findIndex(item => item.pullRequest.number === number);
    if (admittedIndex < 0) {
      // GitHub may remove a candidate before the first snapshot. That
      // acknowledged attempt still consumes its budget without compensation.
      await recordAcknowledgedAdmission();
      return;
    }
    const predecessors = {base: afterQueue.base, entries: afterQueue.entries.slice(0, admittedIndex)};
    // Enqueue can materialize/rebuild candidate commits for the same PR heads.
    // Only changes to the base or ordered predecessor identities invalidate
    // the dependency inputs after our own enqueue.
    const predecessorIdentity = queue => [queue.base, queue.entries.map(item => [
      item.id, item.pullRequest.number, item.pullRequest.headRefOid, item.pullRequest.baseRefName,
    ])];
    if (JSON.stringify(predecessorIdentity(predecessors)) !== JSON.stringify(predecessorIdentity(initialQueue))) {
      // A manual enqueue or base move raced our final pre-enqueue snapshot.
      // Remove this admission before recording consumption; do not invalidate
      // unrelated predecessors or accept their unprobed dependency changes.
      await dequeue(github, after);
      const removed = await readQueueSnapshot(github, context, branch);
      if (removed.entries.some(item => item.pullRequest.number === number)) {
        throw new Error('Compensating dequeue not confirmed');
      }
      if (reservation) {
        const removal = await latestQueueEvent(github, context, after);
        if (removal?.__typename !== 'RemovedFromMergeQueueEvent' || typeof removal.id !== 'string' || !removal.id || removal.id === admission.removal ||
            removal.reason !== 'manually_removed' || removal.actor?.__typename !== 'Bot' ||
            !['github-actions', 'github-actions[bot]'].includes(removal.actor.login)) {
          throw new Error('Compensating removal event not confirmed');
        }
        const consumed = statuses.find(item => item.context === 'queue-admission-attempt');
        if (!Number.isSafeInteger(consumed?.id) || consumed.id <= 0) throw new Error('Missing consumed admission for compensation');
        await github.rest.repos.createCommitStatus({...context.repo, sha:pr.head.sha,
          context:'queue-admission-retry', state:'error',
          description:`Retry ${branch}; CI attempts ${admission.fingerprint}.`,
          target_url:`https://github.com/${context.repo.owner}/${context.repo.repo}/actions/runs/${context.runId}#queue-retry-compensation=${consumed.id}:${admission.fingerprint}:${encodeURIComponent(removal.id)}`});
      }
      return;
    }
    if (snapshot(after) !== before || JSON.stringify(await admissionPassed(github, context, after, {now, reservation, afterEnqueue:true})) !== JSON.stringify(admission) ||
        !await queueEnabled({github, context, branch, root})) {
      entries = await readQueue(github, context, branch);
      await invalidateQueue(github, context, entries, number);
      await dequeue(github, after);
      await report('PR eligibility changed; awaiting fresh admission.');
    } else {
      await recordAcknowledgedAdmission();
      await report('Queued; awaiting merge-group checks.', 'success');
      // GitHub can prepare the candidate between enqueue and our follow-up
      // snapshot. Dispatch still verifies the exact PR ref and current queue.
      const head = enqueued.enqueuePullRequest.mergeQueueEntry.headCommit?.oid ??
        afterQueue.entries[admittedIndex].headCommit?.oid;
      if (SHA.test(head || '')) return {number, baseRef:branch, head};
    }
  } catch (error) {
    // An enqueue may have succeeded even if its response was lost. Refresh the
    // queue and attempt removal independently of status/API failures.
    const errors = [error];
    // An acknowledged enqueue followed by an unreadable snapshot must not
    // silently regain its initial-admission budget either.
    if (recordAcknowledgedAdmission) {
      try { await recordAcknowledgedAdmission(); }
      catch (statusError) { errors.push(statusError); }
    }
    let removalRequired = Boolean(entry);
    let invalidationNumber = number;
    if (enqueueAttempted) {
      try {
        entries = await readQueue(github, context, branch);
        removalRequired = entries.some(current => current.pullRequest.number === number);
      } catch (refreshError) {
        errors.push(refreshError);
        removalRequired = true;
        invalidationNumber = undefined; // The refreshed membership is unknown.
      }
    }
    // A rejected enqueue with confirmed absence must not revoke unrelated
    // candidates. An unreadable response still requires conservative cleanup.
    if (removalRequired) {
      try { await invalidateQueue(github, context, entries, invalidationNumber); }
      catch (statusError) { errors.push(statusError); }
      if (pr) {
        try { await dequeue(github, pr); }
        catch (dequeueError) { errors.push(dequeueError); }
      }
    }
    const blocker = enqueueAttempted && !enqueueConfirmed && !removalRequired && errors.length === 1
      ? enqueueBlocker(error) : null;
    if (blocker) {
      if (blocker === WORKFLOW_PERMISSION_BLOCKER) {
        try {
          await github.rest.repos.createCommitStatus({...context.repo, sha: pr.head.sha,
            ...workflowPermissionReceipt(context, pr, initialQueue.base)});
        } catch (receiptError) {
          core?.warning?.(`PR #${number}: could not record workflow-permission cooldown: ${receiptError.message}`);
        }
      }
      await report(blocker);
      core?.info?.(`PR #${number}: ${blocker}`);
      return;
    }
    await report('Admission could not be verified; see the queue controller logs.');
    throw new Error(errors.map(failure => failure.message).join('; '));
  }
}

async function eventTargets(github, context) {
  if (context.eventName === 'workflow_dispatch') {
    const branch = context.payload.repository?.default_branch;
    const number = Number(context.payload.inputs?.pr_number);
    const head = context.payload.inputs?.head_sha;
    if (!['main', 'master'].includes(branch) || context.ref !== `refs/heads/${branch}` ||
        !Number.isSafeInteger(number) || number <= 0 || !SHA.test(head || '')) {
      throw new Error('Invalid trusted queue admission wakeup');
    }
    const pr = await readPR(github, context, number);
    return pr.head?.sha === head ? [{number, branch:pr.base?.ref, expectedHead:head}] : [];
  }
  if (context.eventName === 'pull_request_target') {
    const number = context.payload.pull_request?.number;
    if (!Number.isSafeInteger(number) || number <= 0) throw new Error('Invalid PR event number');
    const pr = await readPR(github, context, number);
    // On a retarget, revoke stale membership in the old queue before trying
    // the new base. GitHub can deliver the event after a later base change.
    const branches = new Set([context.payload.changes?.base?.ref?.from,
      context.payload.pull_request.base?.ref, pr.base?.ref]);
    return [...branches].filter(branch => QUEUE_BRANCHES.includes(branch)).map(branch => ({number, branch}));
  }
  if (context.eventName !== 'workflow_run') throw new Error('Unsupported queue admission event');
  const run = context.payload.workflow_run;
  if (run?.event !== 'pull_request') return [];
  if (!SHA.test(run.head_sha || '') || typeof run.head_branch !== 'string' || !run.head_branch ||
      typeof run.head_repository?.owner?.login !== 'string' || !run.head_repository.owner.login ||
      typeof run.head_repository.full_name !== 'string' ||
      !run.head_repository.full_name.startsWith(`${run.head_repository.owner.login}/`)) {
    throw new Error('Invalid workflow head identity for queue admission');
  }
  const headMatches = pr => pr.head?.sha === run.head_sha && pr.head?.ref === run.head_branch &&
    pr.head?.repo?.full_name === run.head_repository.full_name;
  const links = run.pull_requests || [];
  if (!Array.isArray(links)) throw new Error('Invalid workflow PR links');
  let pr;
  if (links.length) {
    if (links.length !== 1) return [];
    const number = links[0]?.number;
    if (!Number.isSafeInteger(number) || number <= 0) throw new Error('Invalid workflow PR number');
    pr = await readPR(github, context, number);
    if (!headMatches(pr)) return [];
  } else {
    // GitHub can omit links for forks. A head shared by multiple PRs is
    // ambiguous, so let scheduled recovery examine those PRs independently.
    const prs = await github.paginate(github.rest.pulls.list, {
      ...context.repo, state: 'open',
      head: `${run.head_repository.owner.login}:${run.head_branch}`, per_page: 100,
    });
    if (!Array.isArray(prs)) throw new Error('Invalid workflow PR discovery response');
    const matches = prs.filter(headMatches);
    if (matches.length !== 1) return [];
    [pr] = matches;
  }
  if (!Number.isSafeInteger(pr.number) || pr.number <= 0) throw new Error('Invalid workflow PR number');
  return [{number:pr.number, branch:pr.base?.ref, expectedHead:run.head_sha,
    expectedRepo:run.head_repository.full_name, expectedRef:run.head_branch}];
}

// Scheduled discovery can skip an unqueued PR only when its diagnostic already
// describes the blocker. Any candidate for a write takes the normal fresh path.
async function unchangedBlockers(github, context, branch, listed, core) {
  const repository = `${context.repo.owner}/${context.repo.repo}`;
  const unchanged = new Set();
  const candidates = listed.map(pr => ({
    pr, reason: policyReason({...pr, merged: false}, repository, branch),
  })).filter(({reason}) => reason !== INCOMPLETE_PR);
  for (let start = 0; start < candidates.length; start += 50) {
    const batch = candidates.slice(start, start + 50);
    // Both interpolated values have already passed the sweep's number and SHA checks.
    const fields = batch.map(({pr}) => `pr${pr.number}: object(oid:"${pr.head.sha}") {
      ... on Commit { oid status { ci: context(name:"ci-passed") { state }
        diagnostic: context(name:"merge-queue-admission") { state description targetUrl } } }
    }`);
    try {
      const result = await github.graphql(`query AdmissionDiscovery($owner:String!, $repo:String!) {
        repository(owner:$owner, name:$repo) { nameWithOwner ${fields.join('\n')} }
      }`, context.repo);
      if (result?.errors || result?.repository?.nameWithOwner !== repository) continue;
      for (const {pr, reason} of batch) {
        const commit = result.repository[`pr${pr.number}`];
        const status = commit?.status;
        if (commit?.oid !== pr.head.sha || !status) continue;
        // Failure needs gate recovery. Success needs full attempt/retry evidence.
        if (status.ci !== null) {
          const gate = status.ci?.state;
          if (!['EXPECTED', 'PENDING', 'SUCCESS', 'FAILURE', 'ERROR'].includes(gate)) continue;
          if (!reason && !['EXPECTED', 'PENDING'].includes(gate)) continue;
        }
        const diagnostic = status.diagnostic;
        if (diagnostic?.state === 'PENDING' && diagnostic.description === (reason || WAITING_FOR_CI) &&
            diagnostic.targetUrl === `https://github.com/${repository}/pull/${pr.number}`) unchanged.add(pr.number);
      }
    } catch (error) {
      core.info(`Admission discovery on ${branch} fell back to individual reads: ${error.message}`);
    }
  }
  return unchanged;
}

async function sweep({github, context, root, core, discovery, queueOnly = false, now, onFailure, conflictCheck}) {
  const cache = new Map();
  if (context.eventName !== 'schedule') {
    if (!loadPolicy(root).enabled_branches.length) return [];
    const candidates = [];
    for (const target of await eventTargets(github, context)) {
      const admitted = await reconcilePR({github, context, ...target, root, core, now, onFailure, conflictCheck, cache});
      if (admitted) candidates.push(admitted);
    }
    return candidates;
  }
  discovery ??= discoveryPolicy({github, context, root});
  const failures = [];
  for (const branch of await discovery.branches()) {
    // A broken queue must not prevent other enabled branches from progressing.
    try {
      await discovery.verifyRule(branch);
      const entries = await readQueue(github, context, branch);
      const listed = await github.paginate(github.rest.pulls.list, {
        ...context.repo, base: branch, state: 'open', per_page: 100,
      });
      if (!Array.isArray(listed)) throw new Error('Invalid ready PR discovery response');
      // Scheduled recovery catches PRs whose event was missed or replaced. The label
      // is only a cheap filter; reconcilePR rechecks authoritative fresh evidence.
      const ready = listed.filter(pr => pr.labels?.some(label => label.name === 'ci-passed') &&
        !policyReason({...pr, merged: false}, `${context.repo.owner}/${context.repo.repo}`, branch));
      const numbers = new Set([...(queueOnly ? ready : listed).map(pr => pr.number),
        ...entries.map(entry => entry.pullRequest.number)]);
      if (numbers.size > 256 || [...numbers].some(number => !Number.isSafeInteger(number) || number <= 0)) {
        throw new Error('Queue admission sweep exceeds bounds or has invalid PR identities');
      }
      let policies;
      try {
        policies = await readQueuePRs(github, context, entries, true);
      } catch (error) {
        await invalidateQueue(github, context, entries);
        throw error;
      }
      const healthy = new Set(entries.filter((entry, index) =>
        !policyReason(policies[index], `${context.repo.owner}/${context.repo.repo}`, branch) &&
        policies[index].head.sha === entry.pullRequest.headRefOid).map(entry => entry.pullRequest.number));
      const queued = new Set(entries.map(entry => entry.pullRequest.number));
      const unchanged = await unchangedBlockers(github, context, branch,
        listed.filter(pr => numbers.has(pr.number) && !queued.has(pr.number)), core);
      for (const number of numbers) {
        if (unchanged.has(number)) continue;
        // Healthy queued members cannot be newly admitted. Invalid members retain
        // the existing fresh read and fail-closed invalidation/dequeue path.
        if (healthy.has(number)) {
          const pr = policies[entries.findIndex(entry => entry.pullRequest.number === number)];
          await publishAdmissionStatus({github, context, pr, core, queuedDiagnostic: pr.queuedDiagnostic, state: 'success',
            description: 'Queued; awaiting merge-group checks.'});
          continue;
        }
        try {
          await reconcilePR({github, context, number, branch, discovery, root, core, now, onFailure, conflictCheck, cache});
        } catch (error) {
          failures.push(`#${number}: ${error.message}`);
        }
      }
    } catch (error) {
      failures.push(`${branch}: ${error.message}`);
    }
  }
  if (failures.length) throw new Error(failures.join('; '));
  core.info('Merge queue admission sweep complete.');
}

module.exports = {UnsettledQueuePositions, MissingQueueCandidate, policyReason, snapshot, readQueue, inspectQueue, inspectDispatchSnapshot, reconcilePR, sweep};
