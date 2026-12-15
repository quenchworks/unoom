# unoom

Find Kubernetes containers killed by, or living at, their memory limits.

`unoom top` needs nothing installed. It reads every pod's status (OOM kills) and every kubelet's cAdvisor
metrics through the API server, and ranks the containers by recent OOM kills, then by working set against
`limits.memory`:

```bash
go install github.com/quenchworks/unoom/src/cmd/unoom@latest
unoom top -n shop
# NAMESPACE  POD                     CONTAINER  OOM     RESTARTS  WORKING SET  LIMIT  USED
# shop       leaky-688b7c545-9w59v   app        killed  1         1Mi          64Mi   3%
# shop       steady-98847f57c-6wjm6  app                0         2Mi          128Mi  2%
```

It needs list on pods and nodes and get on nodes/proxy. `--since` (default 24h) sets how recent an OOM kill
must be to count.

unoom is part of the [QuenchWorks](https://quench-works.com) tools, next to
[unthrottle](https://github.com/quenchworks/unthrottle). The node agent, the operator with its MemoryReports,
opt-in limit raises and the admission policy export are on the way in [#1](https://github.com/quenchworks/unoom/issues/1).

## License

MIT
