FROM docker.io/library/ubuntu@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates jq skopeo=1.13.3+ds1-2ubuntu0.24.04.3 umoci=0.4.7+ds-4ubuntu0.24.04.3 \
    && dpkg-query -W skopeo umoci \
    && rm -rf /var/lib/apt/lists/*
