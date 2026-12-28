# Generate an immutability policy

Generate a `ValidatingAdmissionPolicy` and a denying binding for each served
CRD version (Kubernetes 1.30 or newer):

```sh
go run . -mutable spec.displayName,metadata.labels,metadata.resourceVersion config/crd/bases/syn.tools_clusters.yaml > policy.yaml
```

Use `-match-condition` to add a CEL match condition to the generated policy.
For example, `-match-condition "object.metadata.name.startsWith('c-')"` limits
the policy to objects whose names start with `c-`.

Use `-name` to set the policy and binding name. If the CRD has multiple served
versions, the version is appended to the name (for example, `my-policy.v1`).
Without `-name`, the existing `immutable.<version>.<crd-name>` names are used.

Repeat `-mutable` or use comma-separated, dot-delimited JSON field paths.
All other fields, including metadata and status, are immutable. Explicitly
allow metadata and status fields needed by controllers and normal Kubernetes
operations; otherwise updates, including deletion/finalization, may be denied.
Generated comparisons use CEL optional field selections to preserve field
presence when checking immutability.
The policies match updates to the resource and its status subresource, not
creates. Review the output before applying it.

Paths may descend through fixed-property objects only; allow an entire map or
list to make it mutable. Paths must exist in every served version. Field names
containing dots cannot be specified as mutable paths. The generator rejects
scale subresources and attempts to descend into embedded resources or objects
with preserved unknown fields or additional properties. CEL expressions for
field names requiring bracket notation can produce type-checking warnings, but
are evaluated against the actual resource at admission time.
Allowing a nested field also allows its otherwise-empty parent objects to be
added or removed.
