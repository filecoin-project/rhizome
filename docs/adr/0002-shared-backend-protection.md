# Share backend protection across client-facing deployments

Rhizome serves client datasets on multiple chains, with one FWSS binding per chain and [one pinned backend chain](../design/storage-model.md#reuse-compatibility) per database. Clients can share compatible placements for the same PieceCID while their memberships, proofs, and payments stay separate. A backend chain outage can delay commitments and repair even when a client chain is healthy.
