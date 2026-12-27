### Fixed — Inherited-FD audit close-on-exec repair race (#711)

- Pin audited descriptors with a private `FD_CLOEXEC` duplicate before running `maySetCloexec` outside `syscall.ForkLock`, then re-verify under `syscall.ForkLock.Lock` (using `kcmp(KCMP_FILE)` on Linux and pinned open-descriptor/control-unit identity checks on macOS/Unix) that the descriptor still names the same open file description before calling `F_SETFD`.
- Drain transient `syscall.ForkLock.RLock` windows before flagging a descriptor as inheritable without holding `ForkLock` across callbacks, preventing recursive `ForkLock.RLock` deadlocks with `kernelControlID` and leaving refusal behavior unchanged on both sandbox backends.
- Add deterministic close-and-reuse and concurrent `ForkLock` non-deadlock tests.
