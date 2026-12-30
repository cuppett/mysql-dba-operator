# Release notes — curated additions for `vX.Y.Z`

Copy this file to `docs/release-notes/vX.Y.Z.md` when a release needs notes that
the generator cannot derive from git. `hack/generate-release-notes.py` embeds
the file verbatim under **Upgrade & Migration Notes**; when the file is absent the
generator writes the default "no breaking changes reported" line instead.

Keep it to what an operator of the previous release has to know. Generated
sections (digest-pinned images, upgrade edge, commit list, install commands) are
added by the generator — do not repeat them here.

## Breaking changes

- None. *(or: state exactly what breaks and who is affected)*

## Upgrade steps

1. *(e.g. apply the new install manifest, or move central `AdminConnection`
   resources to the admin namespace)*

## Deprecations

- None. *(what is deprecated in this release and what replaces it)*

## Notable changes

- *(behaviour changes worth calling out that the commit list does not make obvious)*
