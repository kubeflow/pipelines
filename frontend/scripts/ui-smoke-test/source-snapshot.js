const crypto = require('node:crypto');

// A base capture also records the HEAD snapshot. Only the head deployment must match it.
function validateSourceSnapshot(source, role, semantic) {
  const revision = source.revision;
  const oid = /^(?:[a-f0-9]{40}|[a-f0-9]{64})$/;
  if (
    typeof revision?.commit !== 'string' ||
    typeof revision?.tree !== 'string' ||
    source.schemaVersion !== 'ui-smoke-source/v1' ||
    !oid.test(revision?.commit) ||
    !oid.test(revision?.tree)
  ) {
    throw new Error(`${role} source provenance has an invalid snapshot revision.`);
  }
  const hash = crypto.createHash('sha256');
  for (const value of [source.schemaVersion, revision.commit, revision.tree]) {
    hash.update(`${Buffer.byteLength(value)}:${value}`);
  }
  if (source.fingerprint !== `sha256:${hash.digest('hex')}`) {
    throw new Error(`${role} source provenance fingerprint does not match its snapshot.`);
  }
  if (role === 'head') {
    const deployed = semantic?.deployments?.head?.revision;
    if (
      deployed?.commit !== revision.commit ||
      deployed?.tree !== revision.tree ||
      deployed?.sourceFingerprint !== source.fingerprint
    ) {
      throw new Error('Head semantic revision does not match its source snapshot.');
    }
  }
}

module.exports = { validateSourceSnapshot };
