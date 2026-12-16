# syntax=docker/dockerfile:1
# Multi-stage slim runtime image:
#   1. llmd         - static Go supervisor binary
#   2. strata-build - compiles Strata engine (SC117 + Qwen4 q4_lite + CPU strata-vision) and collects CUDA runtime libs
#   3. runtime      - minimal ubuntu:24.04 with binaries, CUDA .so libs, Python runtime venv, llmd and monitoring stack
# Build context is the repository root: docker build -f image/Dockerfile .
# Model weights are NOT in the image: llmd downloads the pinned revision from the selected manifest with SHA256 checks.

FROM golang:1.27 AS llmd
WORKDIR /src
COPY go.mod go.sum ./
COPY internal/profiles internal/profiles
COPY cmd/llmd cmd/llmd
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /llmd ./cmd/llmd

FROM nvidia/cuda:13.0.0-devel-ubuntu24.04 AS strata-build
ENV DEBIAN_FRONTEND=noninteractive PYTHONUNBUFFERED=1 LANG=C.UTF-8
RUN set -eu; \
    for attempt in 1 2 3; do \
      rm -rf /var/lib/apt/lists/*; \
      if apt-get -o Acquire::Retries=5 update && apt-get -o Acquire::Retries=5 install -y --no-install-recommends --fix-missing \
          build-essential ca-certificates curl git libatomic1 libgomp1 libnuma1 \
          python3 python3-pip python3-venv; then \
        break; \
      fi; \
      [ "$attempt" -lt 3 ] || exit 1; \
      sleep 10; \
    done; \
    rm -rf /var/lib/apt/lists/*

# The engine is compiled here the way Strata's own Dockerfile.src does it: docker build has no GPU, so the CUDA
# architectures are fixed (a fat binary with a cubin per arch: RTX 30 = 86, RTX 40 = 89, RTX 50 = 120).
# Official Niko1221/Strata v0.2.33 (engine 0.1.83: RTX 3090 bit-exact Qwen4 kernels, picture queue fix, CUDA VRAM optimizations).
ARG STRATA_REPO=https://github.com/Niko1221/Strata
ARG STRATA_COMMIT=4f07a6b1821ddb9f367ed113d68341d7761b1ceb
ARG CUDA_ARCHITECTURES=86;89;120
WORKDIR /src/strata
RUN git init -q . && git fetch -q --depth 1 "$STRATA_REPO" "$STRATA_COMMIT" && git checkout -q FETCH_HEAD \
    && python3 -m venv /tmp/build-venv && /tmp/build-venv/bin/pip install --no-cache-dir -r terminal/requirements-build.txt \
    && python3 -m venv /opt/strata/.venv && /opt/strata/.venv/bin/pip install --no-cache-dir -r terminal/requirements.txt

# STRATA_PORTABLE: without it the engine is compiled for the CPU of the build host, and an engine built on a runner
# with AVX-512 dies with "Illegal instruction" on a rented machine without it. Portable is the AVX2 set.
RUN set -eu; \
    export PATH="/tmp/build-venv/bin:$PATH"; \
    real=""; for a in $(echo "$CUDA_ARCHITECTURES" | tr ';,' '  '); do real="$real;${a}-real"; done; real=${real#;}; \
    last=$(echo "$CUDA_ARCHITECTURES" | tr ';,' '  ' | awk '{print $NF}'); \
    arch="${real};${last}-virtual"; \
    cmake -G Ninja -S engine -B build -DCMAKE_BUILD_TYPE=Release \
        -DSTRATA_ENABLE_CUDA=ON -DSTRATA_BUILD_TESTS=OFF -DSTRATA_PORTABLE=ON \
        -DSTRATA_EXPERIMENTAL_SM60=OFF -DSTRATA_BUILD_HY4=OFF -DSTRATA_BUILD_INKLING=OFF -DSTRATA_BUILD_INKLING2=OFF \
        -DSTRATA_NATIVE_EXPERTS=ON -DSTRATA_Q6K_EXPERTS=ON \
        "-DCMAKE_CUDA_ARCHITECTURES=${arch}"; \
    cmake --build build --target strata -j "$(nproc)"; \
    install -D build/strata /opt/strata/bin/strata; \
    rm -rf build; \
    cmake -G Ninja -S engine -B build-q4 -DCMAKE_BUILD_TYPE=Release \
        -DSTRATA_ENABLE_CUDA=ON -DSTRATA_BUILD_TESTS=OFF -DSTRATA_PORTABLE=ON \
        -DSTRATA_EXPERIMENTAL_SM60=OFF -DSTRATA_BUILD_HY4=OFF -DSTRATA_BUILD_INKLING=OFF -DSTRATA_BUILD_INKLING2=OFF \
        -DSTRATA_NATIVE_EXPERTS=ON -DSTRATA_Q6K_EXPERTS=ON \
        -DSTRATA_GEOMETRY=q4_lite -DSTRATA_WINDOW_MAX_T=64 \
        "-DCMAKE_CUDA_ARCHITECTURES=${arch}"; \
    cmake --build build-q4 --target strata -j "$(nproc)"; \
    install -D build-q4/strata /opt/strata/bin/qwen4/strata; \
    rm -rf build-q4; \
    cmake -G Ninja -S terminal/tools/vision -B build-vision -DCMAKE_BUILD_TYPE=Release \
        -DSTRATA_VISION_CUDA=OFF -DSTRATA_PORTABLE=ON; \
    cmake --build build-vision --target strata-vision -j "$(nproc)"; \
    install -D build-vision/bin/strata-vision /opt/strata/bin/strata-vision; \
    rm -rf build-vision; \
    mkdir -p /opt/strata/lib; \
    python3 tools/packaging/collect_libs.py --binary /opt/strata/bin/strata --search /usr/local/cuda/lib64 --out /opt/strata/lib --also 'libcublasLt.so*'; \
    python3 tools/packaging/collect_libs.py --binary /opt/strata/bin/qwen4/strata --search /usr/local/cuda/lib64 --out /opt/strata/lib --also 'libcublasLt.so*'; \
    cp -a terminal /opt/strata/terminal; \
    if [ -d engine/third_party/strata-gguf-py ]; then \
      mkdir -p /opt/strata/terminal/third_party; \
      cp -a engine/third_party/strata-gguf-py /opt/strata/terminal/third_party/strata-gguf-py; \
    fi; \
    rm -rf /opt/strata/terminal/tools/vision /tmp/build-venv

FROM ubuntu:24.04 AS runtime
ENV DEBIAN_FRONTEND=noninteractive PYTHONUNBUFFERED=1 LANG=C.UTF-8 \
    NVIDIA_VISIBLE_DEVICES=all NVIDIA_DRIVER_CAPABILITIES=compute,utility
RUN set -eu; \
    for attempt in 1 2 3; do \
      rm -rf /var/lib/apt/lists/*; \
      if apt-get -o Acquire::Retries=5 update && apt-get -o Acquire::Retries=5 install -y --no-install-recommends --fix-missing \
          ca-certificates curl libatomic1 libgomp1 libnuma1 openssh-server procps python3 unzip zlib1g; then \
        break; \
      fi; \
      [ "$attempt" -lt 3 ] || exit 1; \
      sleep 10; \
    done; \
    rm -rf /var/lib/apt/lists/*

COPY --from=strata-build /opt/strata /opt/strata

# Verify every compiled binary resolves all non-driver shared libs and the Python runtime imports cleanly inside ubuntu:24.04.
RUN set -eu; \
    for bin in /opt/strata/bin/strata /opt/strata/bin/qwen4/strata /opt/strata/bin/strata-vision; do \
      miss=$(LD_LIBRARY_PATH=/opt/strata/lib ldd "$bin" 2>/dev/null | grep 'not found' | grep -v -E 'libcuda\.so|libnvidia|libnvcuvid' || true); \
      if [ -n "$miss" ]; then echo "MISSING LIBRARIES in $bin: $miss"; exit 1; fi; \
    done; \
    /opt/strata/.venv/bin/python -c "import sys; sys.path.insert(0, '/opt/strata/terminal'); import serve.server, numpy, jinja2, PIL, zstandard; print('strata runtime ok')"

# Monitoring stack, all on 127.0.0.1; Grafana is reached through the app's SSH tunnel
ARG PROM=3.16.0
ARG NODE=1.13.1
ARG LOKI=3.7.11
ARG ALLOY=1.22.0
ARG GRAF=13.3.2
RUN curl -fsSL "https://github.com/prometheus/prometheus/releases/download/v${PROM}/prometheus-${PROM}.linux-amd64.tar.gz" | tar -xz -C /opt \
    && mv /opt/prometheus-${PROM}.linux-amd64 /opt/prometheus \
    && curl -fsSL "https://github.com/prometheus/node_exporter/releases/download/v${NODE}/node_exporter-${NODE}.linux-amd64.tar.gz" | tar -xz -C /opt \
    && mv /opt/node_exporter-${NODE}.linux-amd64 /opt/node_exporter \
    && mkdir -p /opt/loki /opt/alloy \
    && curl -fsSL -o /tmp/loki.zip "https://github.com/grafana/loki/releases/download/v${LOKI}/loki-linux-amd64.zip" \
    && unzip -q /tmp/loki.zip -d /opt/loki && mv /opt/loki/loki-linux-amd64 /opt/loki/loki \
    && curl -fsSL -o /tmp/alloy.zip "https://github.com/grafana/alloy/releases/download/v${ALLOY}/alloy-linux-amd64.zip" \
    && unzip -q /tmp/alloy.zip -d /opt/alloy && mv /opt/alloy/alloy-linux-amd64 /opt/alloy/alloy \
    && chmod +x /opt/loki/loki /opt/alloy/alloy && rm -f /tmp/*.zip \
    && curl -fsSL "https://dl.grafana.com/oss/release/grafana-${GRAF}.linux-amd64.tar.gz" | tar -xz -C /opt \
    && mv /opt/grafana-* /opt/grafana

COPY image/monitoring/ /opt/monitoring/
COPY image/model.json /opt/llm/model.json
COPY image/qwen4*.json /opt/llm/
COPY --from=llmd /llmd /usr/local/bin/llmd
WORKDIR /root
ENTRYPOINT []
CMD ["/usr/local/bin/llmd"]
