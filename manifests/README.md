## `manifests`

These deployment manifests have two sources:

- `make manifests` generates `custom-resource-definition.yaml` and `cluster-role.yaml` from the markers in [`pkg/apis/`](../pkg/apis/).
- The remaining deployment manifests are generated from the [`jsonnet` library](../jsonnet/resource-state-metrics/) and copied from [`jsonnet/manifests/`](../jsonnet/manifests/).

Run `make jsonnet_manifests` from the repository root to regenerate the complete set. This target runs `make manifests` first, then generates and copies the `jsonnet` manifests into this directory.

Make changes in the source files; regeneration overwrites edits to the generated YAML files.
