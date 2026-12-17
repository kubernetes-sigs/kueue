# Helm upgrade tests

These tests run Helm's install and upgrade actions on `charts/kueue`, the
experimental Kueue Priority Booster chart and a wrapper chart that depends on
`charts/kueue`, using in-memory release storage and a fake Kubernetes client.
They check the values Helm saves for each release, rendered manager
configuration and container images across upgrades with and without
`--reuse-values`, `--reset-values` and `--reset-then-reuse-values`. Single
renders stay in the charts' `helm unittest` suites.

- `harness_test.go`: the Helm setup, chart builders and helpers.
- `kueue_test.go`: upgrade flags, migration from YAML, and `null` removal.
- `wrapper_test.go`: `charts/kueue` as a dependency of a wrapper chart.
- `image_test.go`: default and explicit image tags across upgrades, including
  upgrades from releases published before the image tag fix.
- `packaging_test.go`: the real packaging script, embedded chart versions and
  verification that packaging leaves the source charts unchanged.

The tests are a separate Go module, so the Helm SDK's dependencies stay apart
from the repository's other modules. Keep `helm.sh/helm/v4` at the version in
`hack/tools/go.mod`. The packaging test requires Bash and the repository's
`bin/helm` and `bin/yq` binaries; `make helm-unit-test` installs them.

Run them with the chart unit tests:

```sh
make helm-unit-test
```

Or on their own:

```sh
cd test/helm && go test -count=1 ./...
```

Disable test result caching with `-count=1` because the chart files are outside
this Go module and changes to them do not invalidate Go's test cache.
