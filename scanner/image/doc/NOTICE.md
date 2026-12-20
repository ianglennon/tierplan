# Third-party software in the tierplan-scanner image

The `tierplan-scanner` image contains one third-party program, Trivy, and a small empty database that TierPlan generated for it.

| | |
|---|---|
| Program | Trivy v0.77.0 by Aqua Security |
| Source | https://github.com/aquasecurity/trivy at tag v0.77.0 |
| Licence | Apache-2.0, the text is in `/licenses/trivy/LICENSE` |
| SHA-256 of the linux/amd64 release tarball (`trivy_0.77.0_Linux-64bit.tar.gz`) | c9504e6ff8184b91e8e7266c84ad8538f76347f1e5488e07cb083855883cd9a6 |
| SHA-256 of the linux/arm64 release tarball (`trivy_0.77.0_Linux-ARM64.tar.gz`) | fd74c0251b136a68532f1cdbe38c3a52c2da1b4f11b0b81f643babfbc36ca595 |
| Signing identity checked at build | https://github.com/aquasecurity/trivy/.github/workflows/reusable-release.yaml@refs/tags/v0.77.0, issued by https://token.actions.githubusercontent.com |

Trivy is not rebuilt for this image. The `trivy` binary is the one from Aqua Security's release tarball for the image's architecture, unmodified. Before the image is built, the release's checksums file is verified with cosign against the signing identity above, and each tarball must equal both its line in that signed file and the SHA-256 recorded here. The build checks the tarball's SHA-256 again before it unpacks anything. Only the `trivy` binary and the `LICENSE` file are taken from the tarball.

Trivy's own dependencies are compiled into its binary. Their licences are checked against TierPlan's allowlist for both architectures, the same way the dependencies of the other TierPlan images are.

The Java database in `/usr/local/share/tierplan-scanner/java-db/` is an empty schema-1 database that TierPlan generated. It holds no Aqua Security data. It exists so that Trivy starts offline when an image holds no Java archives. The vulnerability database that scans use is not in the image: the TierPlan agent installs it on the scanner volume.

The `tierplan-scanner` program in this image (`/usr/local/bin/tierplan-scanner`) is TierPlan's own wrapper and is licensed Apache-2.0. TierPlan's licence text and notice are in this image at `/licenses/tierplan/LICENSE` and `/licenses/tierplan/NOTICE`. Its source is at https://github.com/ianglennon/tierplan in the `scanner` directory. It is a separate program that runs Trivy as a child process; it is not linked with Trivy.

## Vulnerability data

The vulnerability database the scanner reads is Aqua Security's trivy-db, which TierPlan mirrors unmodified. The sources it is built from, and the notices their licences ask for, are listed in one place: https://github.com/ianglennon/tierplan/blob/main/docs/vulnerabilities.md#data-sources-and-credits

This product uses data from the NVD API but is not endorsed or certified by the NVD.
