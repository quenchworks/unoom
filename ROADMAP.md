# Roadmap

What comes next, in rough order. Each line is one change someone can pick up. Shipped changes are in
[CHANGELOG.md](CHANGELOG.md).

## Next

- **Requests from the window.** Suggest `requests.memory` from the window's typical working set, not only the
  limit, so the scheduler places pods on what they use.
- **memory.high.** Report reclaim pressure from `high` events where a runtime sets `memory.high` (cgroup v2
  MemoryQoS), before the limit is reached.
- **Init containers.** Init containers OOM killed during start-up are measured but not raised; raise them too.
- **CronJobs.** Raise the CronJob's job template, so the next run starts with the limit the last one needed.
- **Translations.** README in Arabic and Spanish, as unthrottle has.
