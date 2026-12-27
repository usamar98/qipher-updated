BUILD := .build

.PHONY: spike fetch snapshot bench net clean

## spike: fetch Firecracker, build the rootfs, cold-boot + snapshot, then benchmark restores
spike: snapshot bench

fetch:
	./scripts/fetch.sh

$(BUILD)/envd: cmd/envd/*.go internal/agentproto/*.go
	CGO_ENABLED=0 go build -o $@ ./cmd/envd

$(BUILD)/fcctl: cmd/fcctl/*.go internal/agentproto/*.go
	go build -o $@ ./cmd/fcctl

# Docker image -> tarball -> ext4, all rootless (mke2fs >= 1.47.1 reads tarballs).
$(BUILD)/rootfs.ext4: $(BUILD)/envd rootfs/Dockerfile
	podman build -q -t spike-rootfs -f rootfs/Dockerfile $(BUILD)
	cid=$$(podman create spike-rootfs) && \
	  podman export $$cid -o $(BUILD)/rootfs.tar && \
	  podman rm $$cid >/dev/null
	mkfs.ext4 -F -q -L rootfs -d $(BUILD)/rootfs.tar $@ 1G

snapshot: fetch $(BUILD)/rootfs.ext4 $(BUILD)/fcctl
	$(BUILD)/fcctl boot

bench: $(BUILD)/fcctl
	$(BUILD)/fcctl bench -n 20

## net: rootless per-sandbox network namespace + TAP test (needs a built rootfs)
net: fetch $(BUILD)/rootfs.ext4 $(BUILD)/fcctl
	./scripts/net-test.sh

clean:
	rm -rf $(BUILD)
