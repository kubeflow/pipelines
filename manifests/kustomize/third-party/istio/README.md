# Istio prerequisite patch

Both `deploy-kfp.sh` and `upgrade-test.yml` install this overlay through
`apply_ci_istio` to run Istio 1.31.5 with the
pinned community-distribution 1.31 manifests. It preserves the existing CRDs,
RBAC, mesh configuration, and injection template. The profile prerequisite uses
the same distribution commit and Dashboard 2.0.1.

The image overrides, CNI `CURRENT_AGENT_VERSION`, and injector
`values.global.tag` must advance together. `injector-values.json` is copied from
the rendered upstream `istio-sidecar-injector` ConfigMap; only `global.tag` is
changed. Preserve all other upstream injection settings when refreshing it.
Chart-version labels continue to identify the underlying manifest version.

Release image inventory captures this overlay and injector configuration and
renders the same installation target. Do not replace the images only: newly
injected sidecars would otherwise continue using the old version.

When changing the distribution pin, run this check from the repository root
with Kustomize, Mike Farah’s yq and jq. The check was tested with Kustomize
v5.2.1, yq v4.54.3 and jq 1.8.2. It renders the pinned upstream injector and
compares the full values object after substituting the local tag. If it
prints `false`, regenerate the local file from that ConfigMap and reapply
only the image tag change.

```bash
(
  set -o pipefail
  overlay=manifests/kustomize/third-party/istio/install
  upstream=$(yq -er '.resources[0]' "$overlay/kustomization.yaml") || exit 1
  kustomize build "$upstream" |
    yq -o=json 'select(.kind == "ConfigMap" and .metadata.name == "istio-sidecar-injector") | .data.values | from_json' - |
    jq -s --slurpfile localValues "$overlay/injector-values.json" '
      def injector:
        if length != 1 or (.[0] | type) != "object" then
          error("Expected exactly one injector values object")
        elif (.[0].global.tag | strings | length > 0) // false then .[0]
        else error("Expected a nonempty injector tag")
        end;
      ($localValues | injector) as $local
      | (injector | .global.tag = $local.global.tag) == $local
    '
) || echo "Could not compare injector values. Check the errors above." >&2
```
