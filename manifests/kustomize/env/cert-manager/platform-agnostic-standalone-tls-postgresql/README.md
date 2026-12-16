# Deploying KFP on PostgreSQL with Pod-to-Pod TLS Enabled

This overlay deploys Kubeflow Pipelines in standalone mode on PostgreSQL with
TLS between the KFP components and to PostgreSQL:

- **Between KFP components:** the same pod-to-pod TLS as
  [`platform-agnostic-standalone-tls`](../platform-agnostic-standalone-tls/README.md).
  The API server serves HTTPS with a cert-manager certificate, and the UI,
  persistence agent, scheduled workflow controller, driver and launcher trust
  it. Both overlays share the component in
  `../platform-agnostic-standalone-tls/patches`.
- **Between the API server and PostgreSQL:** the
  [`postgresql-tls`](../postgresql-tls/README.md) component. PostgreSQL accepts
  TCP connections only over TLS, and the API server connects with
  `sslmode=verify-full`. See that README for certificate renewal.

cert-manager must be installed in the cluster before applying this overlay.

Because the `postgresql-tls` component sets `postgresExtraParams`, this overlay
does not need the explicit `sslmode` choice that
[`platform-agnostic-postgresql`](../../platform-agnostic-postgresql/README.md)
requires.
