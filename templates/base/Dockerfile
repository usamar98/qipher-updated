# Base template: a small Linux userland with Python (needed for run_code)
# and common CLI tools.
FROM docker.io/library/python:3.12-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends curl git ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && mkdir -p /home/user
WORKDIR /home/user
