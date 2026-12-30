# llama-server with the Linux Metal (mtlv) backend: llama.cpp's own Metal backend, forwarding to
# the host GPU over the metal-virtio virtio-gpu device. arm64, Debian trixie. PROTOTYPE.
# Build context: a directory holding llama.cpp/ (at LLAMA_CPP_BASE_COMMIT with llama.cpp-mtlv.patch)
# and mtlv/;
# hack/build-llmkube-vm-guest.sh image stages it.
FROM docker.io/library/debian:trixie AS build
RUN apt-get update \
 && apt-get install -y --no-install-recommends g++ cmake make ca-certificates \
 && rm -rf /var/lib/apt/lists/*
COPY llama.cpp /src/llama.cpp
COPY mtlv /src/mtlv
# GGML_NATIVE=OFF so the image runs on any Apple silicon Mac; the GPU does the work.
# Tests are built too, for the `test` target below; the default image doesn't ship them.
RUN cmake -S /src/llama.cpp -B /build \
      -DCMAKE_BUILD_TYPE=Release -DGGML_METAL=ON -DGGML_METAL_MTLV_DIR=/src/mtlv \
      -DLLAMA_CURL=OFF -DLLAMA_BUILD_SERVER=ON -DLLAMA_USE_PREBUILT_UI=OFF -DLLAMA_BUILD_TESTS=ON \
      -DGGML_NATIVE=OFF -DGGML_CPU_ARM_ARCH=armv8.2-a+dotprod+fp16 \
 && cmake --build /build -j"$(nproc)" --target llama-server llama-bench llama-cli llama-simple test-backend-ops

# Test image (--target test): adds llama-simple and test-backend-ops.
FROM docker.io/library/debian:trixie-slim AS test
RUN apt-get update \
 && apt-get install -y --no-install-recommends libgomp1 curl ca-certificates \
 && rm -rf /var/lib/apt/lists/*
COPY --from=build /build/bin/ /app/
ENV LD_LIBRARY_PATH=/app
WORKDIR /app

FROM docker.io/library/debian:trixie-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends libgomp1 curl ca-certificates \
 && rm -rf /var/lib/apt/lists/*
COPY --from=build /build/bin/llama-server /build/bin/llama-bench /build/bin/llama-cli /app/
COPY --from=build /build/bin/*.so* /app/
ENV LD_LIBRARY_PATH=/app
WORKDIR /app
ENTRYPOINT ["/app/llama-server"]
