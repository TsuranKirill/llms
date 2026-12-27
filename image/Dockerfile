# syntax=docker/dockerfile:1
# Multi-stage slim runtime image:
#   1. llmd         - static Go supervisor binary
#   2. strata-build - compiles Strata v0.2.44 engines (Qwen4 q4_lite + CPU strata-vision + Mistral 5 Nano ncx + Muse Glimmer 1.5 strata-glimmer + DeepSeek-V4.1-Flash strata-dsv41)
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

# The engines are compiled for fixed CUDA architectures because docker build has no GPU:
#   RTX 30 = 86 (Ampere), RTX 40 = 89 (Ada), RTX 50 = 120 / 120a (Blackwell).
# Official Niko1221/Strata v0.2.44 (engine 0.1.96 / control 0.1.96: Mistral 5 Nano lossless sampled T=1.0 DMTP-5
# drafting + auto host-RAM conversation cache + NCX_OVERLAP, Muse Glimmer 1.5 sm_86 CUDA speedups, Qwen4 q4_lite
# updates, and DeepSeek-V4.1-Flash strata-dsv41 improvements).
ARG STRATA_REPO=https://github.com/Niko1221/Strata
ARG STRATA_COMMIT=464a7bde8c67caf98a65a971fa8bc9856720941c
ARG CUDA_ARCHITECTURES=86;89;120
ARG NCX_CUDA_ARCHITECTURES=86;89;120a
WORKDIR /src/strata
RUN git init -q . && git fetch -q --depth 1 "$STRATA_REPO" "$STRATA_COMMIT" && git checkout -q FETCH_HEAD \
    && python3 -m venv /tmp/build-venv && /tmp/build-venv/bin/pip install --no-cache-dir -r terminal/requirements-build.txt \
    && python3 -m venv /opt/strata/.venv && /opt/strata/.venv/bin/pip install --no-cache-dir -r terminal/requirements.txt

# STRATA_PORTABLE: compile Qwen4 & strata-vision for portable AVX2 (ncx already isolates AVX2/AVX-512 per-TU with runtime dispatch).
RUN set -eu; \
    export PATH="/tmp/build-venv/bin:$PATH"; \
    real=""; for a in $(echo "$CUDA_ARCHITECTURES" | tr ';,' '  '); do real="$real;${a}-real"; done; real=${real#;}; \
    last=$(echo "$CUDA_ARCHITECTURES" | tr ';,' '  ' | awk '{print $NF}'); \
    arch="${real};${last}-virtual"; \
    cmake -G Ninja -S engine -B build-q4 -DCMAKE_BUILD_TYPE=Release \
        -DSTRATA_ENABLE_CUDA=ON -DSTRATA_BUILD_TESTS=OFF -DSTRATA_PORTABLE=ON \
        -DSTRATA_EXPERIMENTAL_SM60=OFF -DSTRATA_BUILD_HY4=OFF -DSTRATA_BUILD_INKLING=OFF -DSTRATA_BUILD_INKLING2=OFF \
        -DSTRATA_NATIVE_EXPERTS=ON -DSTRATA_Q6K_EXPERTS=ON \
        -DSTRATA_GEOMETRY=q4_lite -DSTRATA_WINDOW_MAX_T=64 \
        "-DCMAKE_CUDA_ARCHITECTURES=${arch}"; \
    cmake --build build-q4 --target strata -j "$(nproc)"; \
    install -D build-q4/strata /opt/strata/bin/qwen4/strata; \
    rm -rf build-q4; \
    cmake -G Ninja -S engine/src/nemochonk -B build-ncx -DCMAKE_BUILD_TYPE=Release \
        -DNCX_FLEET_RPATH=OFF \
        "-DCMAKE_CUDA_ARCHITECTURES=${NCX_CUDA_ARCHITECTURES}"; \
    cmake --build build-ncx --target ncx -j "$(nproc)"; \
    install -D build-ncx/ncx /opt/strata/bin/strata-nemochonk; \
    rm -rf build-ncx; \
    cmake -G Ninja -S engine/src/glimmer -B build-glimmer -DCMAKE_BUILD_TYPE=Release \
        -DSTRATA_ENABLE_CUDA=ON -DSTRATA_ENABLE_HIP=OFF -DSTRATA_ENABLE_SYCL=OFF -DSTRATA_BUILD_TESTS=OFF \
        "-DCMAKE_CUDA_ARCHITECTURES=${NCX_CUDA_ARCHITECTURES}"; \
    cmake --build build-glimmer --target strata-glimmer -j "$(nproc)"; \
    install -D build-glimmer/strata-glimmer /opt/strata/bin/strata-glimmer; \
    rm -rf build-glimmer; \
    cmake -G Ninja -S engine/src/dsv41 -B build-dsv41 -DCMAKE_BUILD_TYPE=Release \
        -DSTRATA_ENABLE_CUDA=ON -DSTRATA_ENABLE_HIP=OFF -DSTRATA_BUILD_TESTS=OFF \
        "-DCMAKE_CUDA_ARCHITECTURES=${NCX_CUDA_ARCHITECTURES}"; \
    cmake --build build-dsv41 --target strata-dsv41 -j "$(nproc)"; \
    install -D build-dsv41/strata-dsv41 /opt/strata/bin/strata-dsv41; \
    rm -rf build-dsv41; \
    cmake -G Ninja -S terminal/tools/vision -B build-vision -DCMAKE_BUILD_TYPE=Release \
        -DSTRATA_VISION_CUDA=OFF -DSTRATA_PORTABLE=ON; \
    cmake --build build-vision --target strata-vision -j "$(nproc)"; \
    install -D build-vision/bin/strata-vision /opt/strata/bin/strata-vision; \
    rm -rf build-vision; \
    mkdir -p /opt/strata/lib; \
    python3 tools/packaging/collect_libs.py --binary /opt/strata/bin/qwen4/strata --search /usr/local/cuda/lib64 --out /opt/strata/lib --also 'libcublasLt.so*'; \
    python3 tools/packaging/collect_libs.py --binary /opt/strata/bin/strata-nemochonk --search /usr/local/cuda/lib64 --out /opt/strata/lib --also 'libcublasLt.so*'; \
    python3 tools/packaging/collect_libs.py --binary /opt/strata/bin/strata-glimmer --search /usr/local/cuda/lib64 --out /opt/strata/lib --also 'libcublasLt.so*'; \
    python3 tools/packaging/collect_libs.py --binary /opt/strata/bin/strata-dsv41 --search /usr/local/cuda/lib64 --out /opt/strata/lib --also 'libcublasLt.so*'; \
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

# Upstream Strata v0.2.44 clean_shared_defaults() still omits deepseek41 from the ("max",) allowlist even though
# dsv41_family.py and chat_template.jinja map "max" to Reasoning Effort: 100. Patch in runtime stage so strata-build stays cached.
RUN /opt/strata/.venv/bin/python -c 'from pathlib import Path; p = Path("/opt/strata/terminal/serve/server_parts/http_api.py"); s = p.read_text(encoding="utf-8"); old = "if value not in (\"none\", \"low\", \"medium\", \"high\") + ((\"max\",) if hy4 or ling32 or nemochonk else ()) + ((\"xhigh\",) if qwen4 or muse else ()):"; new = "if value not in (\"none\", \"low\", \"medium\", \"high\", \"max\") + ((\"xhigh\",) if qwen4 or muse else ()):"; assert old in s, "http_api.py reasoning_effort guard changed upstream"; p.write_text(s.replace(old, new, 1), encoding="utf-8")'

# Verify every compiled binary resolves all non-driver shared libs and the Python runtime imports cleanly inside ubuntu:24.04.
RUN set -eu; \
    for bin in /opt/strata/bin/qwen4/strata /opt/strata/bin/strata-nemochonk /opt/strata/bin/strata-glimmer /opt/strata/bin/strata-dsv41 /opt/strata/bin/strata-vision; do \
      miss=$(LD_LIBRARY_PATH=/opt/strata/lib ldd "$bin" 2>/dev/null | grep 'not found' | grep -v -E 'libcuda\.so|libnvidia|libnvcuvid' || true); \
      if [ -n "$miss" ]; then echo "MISSING LIBRARIES in $bin: $miss"; exit 1; fi; \
    done; \
    /opt/strata/.venv/bin/python -c "import sys; sys.path.insert(0, '/opt/strata/terminal'); import serve.server, serve.nemochonk_kind, serve.nemochonk_dialect, serve.nemochonk_images, serve.glimmer_kind, serve.muse_kind, serve.muse_dialect, serve.dsv41_kind, serve.dsml, serve.ds_pictures, strata_control.dsv41_family, serve.server_parts.http_api as ha, numpy, jinja2, PIL, zstandard; assert ha.clean_shared_defaults({'reasoning_effort': 'max'})['reasoning_effort'] == 'max'; print('strata runtime ok')"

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
COPY image/*.json /opt/llm/
COPY --from=llmd /llmd /usr/local/bin/llmd
WORKDIR /root
ENTRYPOINT []
CMD ["/usr/local/bin/llmd"]
