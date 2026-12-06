# Supplementary upstream notices

These files preserve notices omitted from the published crate packages. The
manifest binds each record to an exact package version, declared license and
`.cargo_vcs_info.json` commit, plus SHA-256 for every copied file. `source` records
the immutable retrieval URL. The collector rejects drift before publishing its
notice directory. For nacelle, pgrx and pathsearch, the files are the repository's
upstream MIT license at that crate's recorded revision.

The published seahash 4.1.0 and sptr 0.3.2 sources have no standalone license file.
Their unchanged upstream Cargo.toml licensing declarations are retained. The
seahash commit is mirrored at the URL recorded in the manifest and matches the
commit identified by its published crate. `MIT-reference.txt` is the unchanged
standard reference text from enum-map's pinned REUSE license directory; its
placeholder copyright line is not an attribution to either package. No copyright
year or owner has been invented. The inventory distinguishes `upstream_license`,
`upstream_declaration` and `license_reference`; Cargo authors and available SPDX
copyright statements are preserved separately.

This is attribution/provenance evidence, not approval of the complete image,
its source-to-binary correspondence or all redistribution obligations. The image
is excluded from automatic publication pending the full dependency review.
