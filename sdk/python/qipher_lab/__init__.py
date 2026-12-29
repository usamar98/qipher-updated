"""Isolated Qipher Labs for AI agents.

    from qipher_lab import Lab

    with Lab.create() as lab:
        print(lab.run_code("1 + 1").text)
"""

from .lab import (
    CommandHandle,
    CommandResult,
    EntryInfo,
    Execution,
    ExecutionError,
    FilesystemEvent,
    Lab,
    LabError,
    Logs,
    ProcessInfo,
    Pty,
    PtyHandle,
    Result,
    WatchHandle,
)

__all__ = [
    "CommandHandle",
    "CommandResult",
    "EntryInfo",
    "Execution",
    "ExecutionError",
    "FilesystemEvent",
    "Lab",
    "LabError",
    "Logs",
    "ProcessInfo",
    "Pty",
    "PtyHandle",
    "Result",
    "WatchHandle",
]
