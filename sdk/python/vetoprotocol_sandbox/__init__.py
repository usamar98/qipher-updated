"""Secure cloud sandboxes for AI agents.

    from vetoprotocol_sandbox import Sandbox

    with Sandbox.create() as sbx:
        print(sbx.run_code("1 + 1").text)
"""

from .sandbox import (
    CommandHandle,
    CommandResult,
    EntryInfo,
    Execution,
    ExecutionError,
    FilesystemEvent,
    Logs,
    ProcessInfo,
    Pty,
    PtyHandle,
    Result,
    Sandbox,
    SandboxError,
    WatchHandle,
)

__all__ = [
    "CommandHandle",
    "CommandResult",
    "EntryInfo",
    "Execution",
    "ExecutionError",
    "FilesystemEvent",
    "Logs",
    "ProcessInfo",
    "Pty",
    "PtyHandle",
    "Result",
    "Sandbox",
    "SandboxError",
    "WatchHandle",
]
