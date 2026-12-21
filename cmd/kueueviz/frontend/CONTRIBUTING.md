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
