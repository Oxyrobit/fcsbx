# fcsbx build + host dependencies (no root needed except `sudo fcsbx setup`)
CH_VERSION     ?= v55.0
KERNEL_RELEASE ?= ch-release-v7.2.8-20261209
VIRTIOFSD_TAG  ?= v1.15.0
DATA           ?= $(HOME)/.local/share/fcsbx
GH             := https://github.com/cloud-hypervisor
VERSION        ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build install deps template
build:
	go vet ./... && go build -ldflags "-X main.version=$(VERSION)" -o bin/fcsbx .

# mv over the old binary: running supervisors keep their inode (no "text file busy")
install: build
	install -D -m755 bin/fcsbx $(HOME)/.local/bin/fcsbx.new && mv -f $(HOME)/.local/bin/fcsbx.new $(HOME)/.local/bin/fcsbx

deps: $(DATA)/bin/cloud-hypervisor $(DATA)/bin/virtiofsd $(DATA)/vmlinux

$(DATA)/bin/cloud-hypervisor:
	install -d $(DATA)/bin
	curl -fL -o $@ $(GH)/cloud-hypervisor/releases/download/$(CH_VERSION)/cloud-hypervisor-static && chmod +x $@
	curl -fL -o $(DATA)/bin/ch-remote $(GH)/cloud-hypervisor/releases/download/$(CH_VERSION)/ch-remote-static && chmod +x $(DATA)/bin/ch-remote

$(DATA)/vmlinux:
	curl -fL -o $@ $(GH)/linux/releases/download/$(KERNEL_RELEASE)/vmlinux-x86_64

# virtiofsd has no release binaries: build in a Debian 12 container (libcap-ng/libseccomp dev)
$(DATA)/bin/virtiofsd:
	install -d $(DATA)/bin dl
	[ -d dl/virtiofsd-src ] || git clone -q --depth 1 -b $(VIRTIOFSD_TAG) https://gitlab.com/virtio-fs/virtiofsd.git dl/virtiofsd-src
	docker run --rm -v $(CURDIR)/dl/virtiofsd-src:/src -w /src rust:1-bookworm sh -c \
	  'apt-get update -qq && apt-get install -y -qq libcap-ng-dev libseccomp-dev >/dev/null && CARGO_TARGET_DIR=/src/target-docker cargo build --release -q && chown -R $(shell id -u):$(shell id -g) /src/target-docker'
	install -m755 dl/virtiofsd-src/target-docker/release/virtiofsd $@

template: install
	$(HOME)/.local/bin/fcsbx template build
