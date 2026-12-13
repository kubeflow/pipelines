# Deploying KFP on PostgreSQL with Pod-to-Pod TLS Enabled

This overlay deploys Kubeflow Pipelines in standalone mode on PostgreSQL with
the same pod-to-pod TLS as
[`platform-agnostic-standalone-tls`](../platform-agnostic-standalone-tls/README.md):
the API server serves HTTPS with a cert-manager certificate, and the UI,
persistence agent, scheduled workflow controller, driver and launcher trust it.
Both overlays share the component in
`../platform-agnostic-standalone-tls/patches`.

cert-manager must be installed in the cluster before applying this overlay.

## Choose the PostgreSQL `sslmode`

This overlay inherits `postgresExtraParams` from `platform-agnostic-postgresql`,
which leaves it empty on purpose: the API server does not start until the
operator chooses an `sslmode`, rather than connecting in plaintext by default.
See [`platform-agnostic-postgresql`](../../platform-agnostic-postgresql/README.md)
for how to set it in an overlay of your own.

Pod-to-pod TLS does not cover the connection from the API server to
PostgreSQL. That connection is protected by the `sslmode` and certificate
settings above, which the operator configures.
