"""Compatibility for scripts written against the original Python SDK."""

from contextlib import closing

from qipher_lab import *  # noqa: F403
from qipher_lab import Lab, LabError as SandboxError


class Sandbox(Lab):
    @property
    def sandbox_id(self):
        return self.lab_id

    @classmethod
    def connect(cls, sandbox_id, **kwargs):
        return super().connect(sandbox_id, **kwargs)

    @classmethod
    def list(cls, *, api_key=None, api_url=None):
        with closing(cls._make_client(api_key, api_url)) as client:
            return client.json("GET", "/sandboxes")
