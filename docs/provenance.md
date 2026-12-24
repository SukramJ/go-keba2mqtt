# Provenance: where facts and files come from

go-keba2mqtt states facts about things it does not own: the KeContact P40, evcc
and Home Assistant. A reader has to be able to check every one of them.

## Where a fact comes from

1. **The wallbox's registers** are those of KEBA's *Modbus TCP Programmers Guide*
   V1.03 (document 135655), available from
   [keba.com/emobility-downloads](https://www.keba.com/emobility-downloads). It is
   © KEBA and not included here. A comment names the section ("guide §3.4.2");
   addresses, codes, units and example values are the guide's, the sentences are
   this project's.
2. **evcc** is cited by version or by file and function
   (<https://github.com/evcc-io/evcc>). `internal/evcc/docs_test.go` holds the
   snippet of [evcc.md](evcc.md) to the topics the bridge publishes.
3. What a wallbox does beyond the guide needs a recorded answer: a diagnostic
   report or the output of `keba-util`. Without one it is marked **unverified**.

## Where the files come from

1. The second line of a file's head names the project's authors, those of
   [`AUTHORS`](../AUTHORS). A file with a portion of another project names it on
   the same line, with holder and licence:

   ```text
   // SPDX-License-Identifier: MIT
   // Copyright (C) 2026 The go-keba2mqtt Authors. Portions derived from <project>, Copyright <years> <holder>, <licence>.
   ```

   A portion is about five statements, members or table rows in the source's
   order that neither a protocol nor a required behaviour fixes; in doubt it is
   one. A test that names a project as where a value, a case or a behaviour is
   from has its notice too.
2. A file, or a connected part of it, that follows a source file function by
   function says so in a comment of its own:
   `// Structure: parallel to <path> (<project>) — <reason>.`
3. Comments and pages are in this project's own words. Another project is
   described, not judged. A comment or a page says what holds and why, without
   the number of a working paper.

`script/headercheck` holds this with the tests: the heads, the notices in
[THIRD-PARTY-NOTICES.md](../THIRD-PARTY-NOTICES.md), the labels, and the lists
beside it (`works.tsv`, `unheaded.tsv`, `decided.tsv`, `labelled.tsv`). It holds
what a file says, not whether it says enough: a portion without a word of it is
found by comparing with the sources, which is a read.
