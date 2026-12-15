# Docling for PDF statements whose text layer pdftotext misreads (see backend/ingest/statement).
# Its own Cloud Run service, called by the backend with an ID token.
#
# Everything is fetched at build time: Python packages, CPU-only torch and every model the PDF
# pipeline uses (layout, table structure, RapidOCR, code/formula, picture classifier). At runtime
# Hugging Face is switched to offline mode and models load from /opt/docling/models, so a missing
# model fails the container at boot instead of reaching out to the internet. CI runs the built
# image with networking disabled to prove it (.github/workflows/docling.yml).
FROM python:3.12-slim-bookworm

ARG DOCLING_SERVE_VERSION=1.41.0
ARG TORCH_INDEX=https://download.pytorch.org/whl/cpu

ENV PIP_NO_CACHE_DIR=1 PIP_DISABLE_PIP_VERSION_CHECK=1 \
    HF_HOME=/opt/docling/hf OMP_NUM_THREADS=4

# libgl/libglib for OpenCV (RapidOCR), curl for the health check.
RUN apt-get update && apt-get install -y --no-install-recommends libgl1 libglib2.0-0 curl \
 && rm -rf /var/lib/apt/lists/*

# CPU-only torch first, so docling's dependency on torch doesn't pull the CUDA build (gigabytes).
RUN pip install --index-url "$TORCH_INDEX" torch torchvision \
 && pip install --extra-index-url "$TORCH_INDEX" "docling-serve==${DOCLING_SERVE_VERSION}"

# Models: the default PDF set (layout, tableformer, code_formula, picture_classifier, rapidocr) plus
# the v2 table model, into a fixed path the service is pointed at below.
RUN docling-tools models download -o /opt/docling/models \
 && docling-tools models download -o /opt/docling/models tableformerv2 \
 && chmod -R a+rX /opt/docling

RUN useradd --system --uid 10001 --home-dir /home/docling --create-home docling
USER docling

# MAX_SYNC_WAIT: a long statement on 2 CPUs can take over the default 120 s; the backend waits up to 300 s.
ENV DOCLING_SERVE_ARTIFACTS_PATH=/opt/docling/models \
    DOCLING_SERVE_LOAD_MODELS_AT_BOOT=true \
    DOCLING_SERVE_ENABLE_UI=false \
    DOCLING_SERVE_ENABLE_REMOTE_SERVICES=false \
    DOCLING_SERVE_SCRATCH_PATH=/tmp/docling \
    DOCLING_SERVE_MAX_SYNC_WAIT=280 \
    HF_HUB_OFFLINE=1 TRANSFORMERS_OFFLINE=1 HF_DATASETS_OFFLINE=1

EXPOSE 8080
# Cloud Run sets PORT.
CMD ["sh", "-c", "exec docling-serve run --host 0.0.0.0 --port ${PORT:-8080}"]
