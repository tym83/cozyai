These Apache-2.0 CRDs are copied unchanged from kubernetes-sigs/kueue v0.21.0,
commit 4a96ab96c2a68a43d735d70bf75d2d7f38f47b17, directory
config/components/crd/bases. They are test fixtures, not installed by this chart.
The tests check rendered objects against upstream schemas, including field pruning
and CEL validation. Refresh them together with the pinned Kueue version.
