FROM ubuntu:22.04

# curl is used by the harness for the in-container sign-psbt test endpoint
# (127.0.0.1:17000). ca-certificates keeps ordinary TLS debugging possible.
RUN apt-get update \
    && apt-get install -y --no-install-recommends curl ca-certificates \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /root

COPY bin/chain33 chain33
COPY bin/chain33-cli chain33-cli
# The rendered chain33*.toml files are produced by run.sh before the image is built.
COPY chain33.test.toml ./
COPY chain33.para*.toml ./

CMD /root/chain33 -f /root/$ChainConfig
