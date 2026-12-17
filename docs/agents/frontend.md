# Frontend

The frontend is React 19, TypeScript, Tailwind CSS 4, Base UI, TanStack Query, Vitest, Prettier, and ESLint. Use the Node version in `frontend/.nvmrc` and the npm version pinned by `frontend/package.json`.

Keep `.nvmrc` and `package.json`'s Node engine identical when advancing Node.
CI, frontend images, release tooling, and browser-integration images read this
shared pin. jsdom 30's CSS dependencies require Node 24.15.0 or newer on Node 24;
do not bypass engine checks to install dependency updates.

```bash
cd frontend
npm ci
npm run build
npm run test:ui
npm run lint
npm run typecheck
npm run format:check
```

Use `npm run mock:api` with `npm start` for mock development, or `npm run start:proxy-and-server` with a cluster. `npm run apis:all` requires Docker.

## Visual capture recovery

Run the [mock-backed capture](../../frontend/docs/ui-modernization/README.md) manually with Chromium. The comparison wrapper requires a baseline revision. It validates the toolchain and uses the same fixed clock for both revisions unless you set `FIXED_TIME=`. Use unique filenames even on case-insensitive filesystems. Base URLs must omit credentials, query strings and fragments.

Inspect each side's `capture-results.json` and the report under `frontend/.visual`. A failed capture still allows the other revision and report generation to run. Font readiness times out after 60 seconds per route. Failed captures fail the command. Pixel changes fail only with `--fail-on-diff`.

The wrapper locks `frontend/.visual/.lock` before clearing old manifests and the report. If a crash leaves the lock behind, verify that no comparison is running before removing the empty directory with `rmdir`.

## React effects

- Use `useEffect` only for external synchronization such as browser APIs, timers, subscriptions, storage, imperative DOM APIs, or external async systems.
- Derive UI state during rendering; put user actions and mutation outcomes in event handlers or mutation callbacks.
- Do not let refreshes reset user-controlled state without an explicit product requirement.
- Do not suppress `react-hooks/exhaustive-deps` unless the invariant is documented and tested.
- For every changed effect, classify it as external sync, derived state, event-driven, state reset, or effect chain. Only external sync is normally acceptable.

When effect behavior changes, add or run a focused regression test for duplicate mutation success, refresh-preserved selections, retry recovery, or unexpected mount-time callbacks.

Prettier uses single quotes, trailing commas, and a 100-character line width.

## Component and styling ownership

Follow [UI component ownership and styling](../../frontend/docs/ui-modernization/architecture.md). Group application components by role; `ui` holds shared primitives. Tailwind/CVA styles small primitives, while colocated stylesheets handle complex layouts with shared tokens. Retain one owner for request state, page chrome, and navigation; changing class syntax alone is not a migration.

## Comparing UI builds during rolling updates

Maintainers can reproduce mixed-version asset failures with two locally served
UI builds or separate test installations. Serve one build per port, for example
by forwarding port 3000 to the current UI Pod and port 3001 to the candidate UI
Pod in a staging installation. Run from the repository root.

```bash
python3 frontend/scripts/check-rolling-ui-assets.py http://localhost:3000/ http://localhost:3001/
```

The check compares the entry scripts and styles served by both UI Pods. In a
multi-user deployment, it skips the root script `/dashboard_lib.bundle.js`,
which the central dashboard supplies. A missing or different Pod-served asset
causes the check to exit nonzero. Lazy-loaded chunks and API compatibility
require separate validation.

Vite changes filenames when asset content changes. A mismatch is expected for
many releases and indicates that a page may need a reload after rollout. Use
this diagnostic to investigate compatibility, never as a release gate.
