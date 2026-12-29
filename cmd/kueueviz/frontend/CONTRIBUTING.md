# Contribution guide


## Local development

Edit `.env` file to match the address of the backend.

```
REACT_APP_WEBSOCKET_URL=wss://localhost:8080
```

Download dependencies and build the frontend:
```
make install build
```

Start npm in dev mode:
```
make debug
```

This will open your browser and enables hot code replacement on the client side.

## Project layout

Sources live in `src`, grouped by role. Put a new file in the folder that
matches what it is:

- `pages/`: components rendered by a route in `App.jsx`, such as `Workloads`
  or `ClusterQueueDetail`.
- `components/`: UI pieces shared by several pages, such as `ErrorMessage`
  or `ViewYamlButton`.
- `context/`: React context providers and their hooks, such as `AuthContext`.
- `hooks/`: custom React hooks, such as `useWebSocket`.
- `utils/`: plain functions with no React code, such as `urlHelper` or
  `workloadStatus`.
- `types/`: TypeScript types for the Kubernetes and Kueue objects the
  dashboard reads, such as `Workload` and `WorkloadConditionType`.
- `testing/`: shared test helpers.

Keep each test next to the file it tests.

Write new files in TypeScript: `.ts`, or `.tsx` when the file contains JSX.
The remaining `.js` and `.jsx` files still build (`allowJs`) until they are
migrated, but they are not type-checked.

## Running tests

Run unit tests:
```
make test
```

Run unit tests with a coverage report (printed to the terminal and written to
`coverage/index.html`):
```
make test-coverage
```

Run ESLint (any warning fails the check, as in CI):
```
make lint
```

Fix the findings ESLint can fix automatically:
```
npm run lint:fix
```

Check the Prettier formatting (as in CI):
```
make format-check
```

Type-check the sources with TypeScript (as in CI):
```
make typecheck
```

Format the sources with Prettier:
```
make format
```

### Writing tests

Component tests live next to the component, as `<Component>.test.tsx`, and use
[Vitest](https://vitest.dev/) with [Testing Library](https://testing-library.com/docs/react-testing-library/intro/)
and the `jsdom` environment. Tests that do not render anything can stay as
`.test.ts`. Vite only parses JSX in `.jsx` and `.tsx` files, so use `.tsx` for
every new test containing JSX.

- Start the file with `// @vitest-environment jsdom`. The default environment
  is `node`.
- Mock `useWebSocket` instead of opening a connection, and use the helpers in
  `src/testing/helpers.jsx` (`mockWebSocket`, `renderWithRouter`, `renderAtRoute`).
  Add `vi.mock('../hooks/useWebSocket', () => ({ default: vi.fn() }))` to the test file,
  since `vi.mock` is hoisted per file.
- Mock `ViewYamlButton` in page tests. It needs an `AuthProvider` and has its own tests.
- Prefer queries by role and visible text (`getByRole`, `getByText`) over
  class names, and add `afterEach(cleanup)`.
- Cover the loading, error and empty states of a component, not only the happy path.
