# NabOS sound package

This directory builds a deterministic OCI artifact containing `assets/sounds`.
The layer is one gzip-compressed tar archive with paths relative to the sounds
directory. `lock.json` pins both the OCI manifest and its layer digest and size.

Run `python3 soundpack/package.py build --output DIR` to generate the layer and
manifest metadata locally, and `python3 soundpack/package.py verify` to check
the committed lock against `assets/sounds`. The build requires Python 3 and GNU gzip. Reproduce the registry layout with:

```sh
python3 soundpack/package.py build --output dist/soundpack
cmp dist/soundpack/lock.json soundpack/lock.json
python3 soundpack/package.py layout --package dist/soundpack --output dist/oci --tag catalog
digest=$(jq -er .manifestDigest soundpack/lock.json)
skopeo copy --preserve-digests oci:dist/oci:catalog "docker://ghcr.io/guilhem/nabos-sounds:pack-${digest#sha256:}"
bash soundpack/check-public.sh
```

CI verifies the generated lock on sound package changes and publishes on trusted main pushes or manual runs on main. Each catalog has a retention tag `pack-<manifest hash>`. Keep old tags so older OS releases and rollbacks continue to work. Image releases consume the digest in their own lock, not `latest` or `main`.

For the first publication, the package owner must make the GHCR package **Public** in its GitHub package settings. Check with `bash soundpack/check-public.sh`, which tests the pinned manifest and blob without credentials. Both release and Edge publication check this before distributing images. Never copy a registry credential onto the SD card.


## Attribution

The package config records the repository URL, the project's NOTICE and the pinned PyNab source revision. See [NOTICE](../NOTICE) for provenance. No additional per-recording license grant is implied by packaging the same media outside the OS image.
