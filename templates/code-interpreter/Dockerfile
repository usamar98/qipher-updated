# Code-interpreter template: Python with the usual data-analysis libraries.
# envd is bind-mounted by the runtime, so templates never need rebuilding when
# envd changes.
FROM docker.io/library/python:3.12-slim
RUN pip install --no-cache-dir numpy pandas matplotlib requests \
 && mkdir -p /home/user
WORKDIR /home/user
