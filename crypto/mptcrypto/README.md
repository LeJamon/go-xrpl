# Confidential MPT native backend

Every node links the XRPLF `mpt-crypto` 1.0.2 package through a fixed C ABI.
The dependency revisions match rippled 3.5.0 (`fc46e966d221aea0b78d9d3088c5c0be4151b79f`).

- `mpt-crypto/1.0.2#b313cef0c1a493eb970ad185b2e9bab7`
- source tag object `bec300394509a0d1bc82fee63b5365dc9e5db20e`
- peeled source commit `376691c5fca7898bd1161b0ac6646109d069ceb9`
- source archive SHA-256 `171f27d8acf88a030bb2480f0aedbfdc523445e429729b824fdd7384cdd730b1`
- `secp256k1/0.7.1#b1f450b7f78a36fff75bb6934a356f3a`
- `openssl/3.6.3#f806de8933e3bf6f01016c6a888cee2e`

Run `just build` to build the daemon. `just test-mpt-crypto` runs
the complete upstream 1.0.2 C/C++ suite before the Go bridge tests. Setup uses the
repository-local `.conan-home` as `CONAN_HOME`, so it neither reads
nor changes the user's global Conan remotes or cache.

The MPT package and the goXRPL secp256k1 shim resolve to the same locked Conan
`secp256k1/0.7.1` package. Setup creates the `libsecp256k1.pc` alias beside
Conan's `secp256k1.pc`, and validates that both names have the same prefix and
library directory before linking. This keeps one native secp256k1 library in the
node process.

The upstream source archive does not contain a license or notice. This
repository therefore does not vendor or redistribute its sources, headers,
libraries, or linked binaries. Obtain legal clearance before distributing a
linked artifact.
