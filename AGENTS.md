# corectx agent guide

- Design and milestones: `docs/design.md`.
- CLI entry point: `cmd/corectx`. Analysis, parsing, and card rendering: `internal/analyse`.
- `make test` runs unit tests. Golden cards are in `internal/analyse/testdata/*.card.md`.
  The inputs are real `gdb` and `dlv` outputs in the same folder.
- `make e2e` needs Docker. It builds the image, crashes the programs in
  `testdata/crashers`, and prints the cards.
- If you change the card format, run `go test ./internal/analyse -update`, then review the diff of the golden files.
- Add a new debugger output format as a fixture `.txt` file and a case in `TestCards`.
