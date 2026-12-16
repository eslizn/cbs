# Corpus Provenance and Licenses

The files under this directory are vendored from the public sqllogictest
suite published by the SQLite project:

- Official source: https://www.sqlite.org/sqllogictest/ (Fossil trunk)
- Vendored mirror: https://github.com/admariner/sqllogictest at commit
  `04b0d198bf9dff62ddfbf0e5d04f5ae63a649ba3` (2026-06-30)

## License

sqllogictest is Copyright (c) 2008 D. Richard Hipp and is freely
redistributable; the upstream COPYRIGHT.md (
https://sqlite.org/sqllogictest/doc/trunk/COPYRIGHT.md ) grants use under
any of the GPL, BSD, MIT or CC0 license terms. The vendored files retain
that license and this provenance notice.

## Differential comparison

The unofficial mirror regenerated embedded expected results against
MySQL 8.x, so this package does not compare against embedded expectations.
Every record runs against the pinned official SQLite 3.55.0 reference
runner (internal/conformance/reference) and against CBS; results, storage
classes, ordering where defined and error categories must match.

## File inventory (SHA-256)

| File | SHA-256 |
|---|---|
| select/select1.test | 7c0d040ee8c2e283e79957eada0f262c3795e9031415adbfe3c2d8feb8bccf6a |
| select/select2.test | a26322705c36e72658ce20677a290d66aa276bcb3f347c5b205096f0f2630c2b |
| evidence/in1.test | d0318c8c824dab647421b237a822e28376c06ae399da01c07aa9431b7a57fab6 |
| evidence/in2.test | 8c48dd4217b0c254fb8e44edf1cc43d31aee75878266721047a819296497d9c2 |
| evidence/slt_lang_aggfunc.test | c9444fc9ad9fd26ee9b88d0a51925edff90bfb6c3aa7c30ee5ea6aa124e463a3 |
| evidence/slt_lang_createtrigger.test | 5ea937e0300d404976e757aea692cee520f48dbcca732247ebe62ffa55fa7e9f |
| evidence/slt_lang_createview.test | 313eda94759b5798e0498b35658900fd1811b347ad3081a378e0a21e78b48113 |
| evidence/slt_lang_dropindex.test | 44392609eed722e9281d30c4c2cc176567c4406a83322d750ad746d7e4f1157a |
| evidence/slt_lang_droptable.test | 4f4ecbc72c6a6d82b5cf54b2905431256ca8a901ff861c82d8d8b6a58ffef04b |
| evidence/slt_lang_droptrigger.test | 281ef3e49e00bdd03200c3c0b8d67223ddcbf07612580fd4e009de95e72626e4 |
| evidence/slt_lang_dropview.test | b57fde4c9d87bda2aa71c52c0fc45c0484e6fea68aae112dafc213feaecdf087 |
| evidence/slt_lang_reindex.test | 399d32a15586fc505cf829e5b660ce8813e1bd7f523c8748dad7091a3cefaeec |
| evidence/slt_lang_replace.test | 7bb1542253d0337cd99078f00d2016dc07858cd232fd9ecfcce0b1fa9ea52bd0 |
| evidence/slt_lang_update.test | 75c0dd5cc3ea56d33f584b7a8fdaa1fc362bb004deca9b0a519422decf5e2de2 |

Hashes match the files exactly as downloaded from the mirror commit above.
To refresh the corpus, re-download from the official source, update this
table and re-run `go test ./internal/conformance/corpus`.