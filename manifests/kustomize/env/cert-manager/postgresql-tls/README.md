# TLS between the API server and PostgreSQL

This Kustomize component encrypts and verifies the connection from the API
server to the PostgreSQL instance deployed by
[`third-party/postgresql`](../../../third-party/postgresql). It is part of
[`platform-agnostic-standalone-tls-postgresql`](../platform-agnostic-standalone-tls-postgresql/README.md),
and can be added to another overlay built on `platform-agnostic-postgresql`:

```yaml
components:
  - ../path/to/manifests/kustomize/env/cert-manager/postgresql-tls
```

cert-manager must be installed in the cluster.

## What it configures

- **Certificates:** a self-signed issuer creates a CA certificate
  (`postgres-tls-ca`, 10 years), and a CA issuer signs the PostgreSQL server
  certificate (`postgres-tls`, 1 year) for `postgres-service` and its
  in-cluster names.
- **PostgreSQL:** serves TLS with the server certificate and uses a
  `pg_hba.conf` that accepts TCP connections only over TLS. Local socket
  connections, used by the image's initialization and the readiness probe,
  are unchanged.
- **API server:** mounts only the CA certificate and connects with
  `sslmode=verify-full`, so it checks both the certificate chain and the host
  name.

## Certificate renewal

cert-manager renews both certificates before they expire. The API server trusts
the CA rather than the server certificate, so a renewed server certificate stays
trusted. PostgreSQL reads its certificate at startup and on reload, so restart
or reload PostgreSQL after the server certificate is renewed, for example with
`kubectl -n kubeflow rollout restart deployment/postgres`.

Renewing the CA does not reissue the server certificate, and by default the
renewed CA has a new private key. A server certificate signed by the old CA then
fails verification. After the CA is renewed:

1. Delete the server certificate's secret so cert-manager reissues it from the
   new CA, and wait for the new certificate:
   `kubectl -n kubeflow delete secret postgres-tls`, then
   `kubectl -n kubeflow wait --for=condition=Ready certificate/postgres-tls`.
2. Confirm the new CA signed it: `ca.crt` in the `postgres-tls` secret must
   match `tls.crt` in the `postgres-tls-ca` secret.
3. Restart PostgreSQL and the API server:
   `kubectl -n kubeflow rollout restart deployment/postgres deployment/ml-pipeline`.

## Limitations

- The component covers the bundled PostgreSQL only. For an external database,
  set `postgresExtraParams` to the `sslmode` and `sslrootcert` that database
  requires, as described in
  [`platform-agnostic-postgresql`](../../platform-agnostic-postgresql/README.md).
- It is for password authentication. A database credential provider configured
  with `DB_TLS_CA_PATH` manages TLS itself and rejects `sslrootcert` in the
  connection parameters.
