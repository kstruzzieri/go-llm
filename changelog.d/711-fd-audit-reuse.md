### Fixed — Inherited-FD audit leaves parent descriptors intact (#711)

- Keep the sandbox descriptor audit read-only so descriptor reuse cannot cause it to mark an unrelated parent descriptor close-on-exec, and refusing a host file cannot release its POSIX record locks by closing a duplicate.
- Exempt the macOS `com.apple.netsrc` resolver socket using Seatbelt's existing child-side descriptor exclusion. The socket remains usable and unchanged in the parent, while sandboxed children start with only their configured stdio descriptors. Other inheritable descriptors remain refused.
- Drain transient `syscall.ForkLock.RLock` windows before treating a descriptor as inheritable, with callbacks outside the lock to avoid recursive-lock deadlocks.
- Cover descriptor reuse, host record-lock preservation, child exclusion for both command lifetimes, unchanged refusal behavior and concurrent `ForkLock` activity.
