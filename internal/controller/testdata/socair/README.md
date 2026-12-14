Real Socair attestations:

- Single-file fixtures (`authorized.dsse.json`, `conditional.dsse.json`,
  `withheld.dsse.json`, `model.sha256`, `operator.pub`): copied from
  `github.com/defilantech/socair-verify`'s testdata, produced by `socair scan`
  and `socair sign` over a single file.
- Model-directory fixtures (`dir-authorized.dsse.json`,
  `dir-conditional.dsse.json`, `dir-withheld.dsse.json`, `dir-files.json`,
  `dir-operator.pub`): produced by `socair scan`, `socair accept`, and
  `socair sign` over a multi-file safetensors directory (`config.json`,
  `1_Pooling/config.json`, `model.safetensors`, `tokenizer.json`,
  `tokenizer_config.json`, `README.md`).

The attestation tests feed these real producer bytes to the controller rather
than envelopes built from the verifier's own types.
