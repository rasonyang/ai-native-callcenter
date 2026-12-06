# Changelog fragments

A change adds its changelog entry as a file in this directory. It never edits
`CHANGELOG.md`: two pull requests that add different files cannot conflict,
which two entries under the same heading of one file did on most merges.
`CHANGELOG.md` is the record of every release and is written once per release
from the fragments (`scripts/changelog.sh release <tag>`).

## Name

```
changelog.d/<number>.<section>.md
changelog.d/<number>.<section>.<n>.md
```

- `<number>` is the issue the change belongs to; the pull request number only
  when there is no issue.
- `<section>` is one of the eight below. A release prints them in this order and
  leaves out the ones with no fragment.

  | Section | Heading |
  | --- | --- |
  | `security` | Security |
  | `upgrade` | Upgrade notes |
  | `breaking` | Breaking (API) |
  | `added` | Added |
  | `changed` | Changed |
  | `fixed` | Fixed |
  | `removed` | Removed |
  | `ci` | Docs and CI |

- A second fragment of the same issue in the same section takes a number:
  `726.changed.2.md`. Entries of one issue in one section may also share a file.
- Within a section, fragments are ordered by number (numerically: 9 before 12),
  then by this suffix.

## Content

The markdown of the entry as it is written in `CHANGELOG.md`: one or more `- `
list items, wrapped lines indented by two spaces. The wording rules are the
same as ever. A fragment is never empty.

## Commands

```sh
make changelog-preview          # the pending sections, as a release would print them
make changelog-check            # names, sections, empty files, no "## Unreleased" in CHANGELOG.md
make changelog-test             # unit test of scripts/changelog.sh
scripts/changelog.sh release v0.9.4   # at release time: see CONTRIBUTING.md
```

`preview` prints the `### ` sections and their entries, without a `## `
heading. This README is the only file in the directory that is not a fragment.
