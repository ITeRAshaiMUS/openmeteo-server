# Benchmark: Go vs TS (history endpoints)

- Date: 2026-12-08 16:31:15 WIB
- Machine: Linux 7.3.4-1-cachyos, 16 CPU, 14.4 GB RAM
- Tool: oha, 5000 requests, 50 concurrent
- Go: http://localhost:4000/api, TS: http://localhost:4001/api
- POST body: `{"date":"2024-01-15"}`, GET query: `from=2024-01-01&to=2024-01-31&tz=UTC`

## Summary

| Server | Endpoint | Req/sec | Avg (ms) | p99 (ms) | 200 OK | Memory MB (before → after) |
|---|---|---|---|---|---|---|
| Go | GET /history/days | 28331.5467 | 1.70 | 11.00 | 5000 / 5000 | 45.1 → 74.9 |
| Go | POST /history (cached) | 38973.0705 | 1.20 | 2.50 | 5000 / 5000 | 45.1 → 74.9 |
| TS | GET /history/days | 8011.5905 | 6.20 | 16.60 | 5000 / 5000 | 121.2 → 228.4 |
| TS | POST /history (cached) | 8997.3221 | 5.50 | 9.60 | 5000 / 5000 | 121.2 → 228.4 |

Notes: the cache was warmed first, so these requests only hit PostgreSQL (no Open-Meteo calls).

## Raw output

### Go: GET /history/days

```
Summary:
  Success rate:	100.00%
  Total:	0.1765 sec
  Slowest:	0.0294 sec
  Fastest:	0.0009 sec
  Average:	0.0017 sec
  Requests/sec:	28331.5467

  Total data:	14.65 KiB
  Size/request:	3 B
  Size/sec:	83.00 KiB

Response time histogram:
  0.001 sec [1]    |
  0.004 sec [4885] |■■■■■■■■■■■■■■■■■■■■■■■■■■■■■■■■
  0.007 sec [36]   |
  0.009 sec [20]   |
  0.012 sec [27]   |
  0.015 sec [14]   |
  0.018 sec [2]    |
  0.021 sec [0]    |
  0.024 sec [2]    |
  0.027 sec [5]    |
  0.029 sec [8]    |

Response time distribution:
  10.00% in 0.0012 sec
  25.00% in 0.0013 sec
  50.00% in 0.0015 sec
  75.00% in 0.0016 sec
  90.00% in 0.0019 sec
  95.00% in 0.0022 sec
  99.00% in 0.0110 sec
  99.90% in 0.0282 sec
  99.99% in 0.0294 sec


Details (average, fastest, slowest):
  DNS+dialup:	0.0004 sec, 0.0001 sec, 0.0009 sec
  DNS-lookup:	0.0000 sec, 0.0000 sec, 0.0001 sec
  First byte:	0.0017 sec, 0.0009 sec, 0.0294 sec

Status code distribution:
  [200] 5000 responses
```

### Go: POST /history (cached)

```
Summary:
  Success rate:	100.00%
  Total:	0.1283 sec
  Slowest:	0.0052 sec
  Fastest:	0.0006 sec
  Average:	0.0012 sec
  Requests/sec:	38973.0705

  Total data:	346.68 KiB
  Size/request:	71 B
  Size/sec:	2.64 MiB

Response time histogram:
  0.001 sec [1]    |
  0.001 sec [1423] |■■■■■■■■■■■■■■
  0.002 sec [3048] |■■■■■■■■■■■■■■■■■■■■■■■■■■■■■■■■
  0.002 sec [438]  |■■■■
  0.002 sec [35]   |
  0.003 sec [18]   |
  0.003 sec [18]   |
  0.004 sec [8]    |
  0.004 sec [7]    |
  0.005 sec [2]    |
  0.005 sec [2]    |

Response time distribution:
  10.00% in 0.0010 sec
  25.00% in 0.0011 sec
  50.00% in 0.0012 sec
  75.00% in 0.0014 sec
  90.00% in 0.0015 sec
  95.00% in 0.0017 sec
  99.00% in 0.0025 sec
  99.90% in 0.0041 sec
  99.99% in 0.0052 sec


Details (average, fastest, slowest):
  DNS+dialup:	0.0004 sec, 0.0001 sec, 0.0017 sec
  DNS-lookup:	0.0000 sec, 0.0000 sec, 0.0001 sec
  First byte:	0.0012 sec, 0.0006 sec, 0.0052 sec

Status code distribution:
  [200] 5000 responses
```

Warm-up response (Go): `{"start":"2024-01-12","end":"2024-01-18","fetched":0,"fromCache":true}`

### TS: GET /history/days

```
Summary:
  Success rate:	100.00%
  Total:	0.6241 sec
  Slowest:	0.1018 sec
  Fastest:	0.0025 sec
  Average:	0.0062 sec
  Requests/sec:	8011.5905

  Total data:	9.77 KiB
  Size/request:	2 B
  Size/sec:	15.65 KiB

Response time histogram:
  0.002 sec [1]    |
  0.012 sec [4923] |■■■■■■■■■■■■■■■■■■■■■■■■■■■■■■■■
  0.022 sec [40]   |
  0.032 sec [11]   |
  0.042 sec [2]    |
  0.052 sec [2]    |
  0.062 sec [4]    |
  0.072 sec [4]    |
  0.082 sec [4]    |
  0.092 sec [4]    |
  0.102 sec [5]    |

Response time distribution:
  10.00% in 0.0044 sec
  25.00% in 0.0046 sec
  50.00% in 0.0050 sec
  75.00% in 0.0061 sec
  90.00% in 0.0093 sec
  95.00% in 0.0099 sec
  99.00% in 0.0166 sec
  99.90% in 0.0924 sec
  99.99% in 0.1018 sec


Details (average, fastest, slowest):
  DNS+dialup:	0.0003 sec, 0.0001 sec, 0.0011 sec
  DNS-lookup:	0.0000 sec, 0.0000 sec, 0.0001 sec
  First byte:	0.0062 sec, 0.0025 sec, 0.1018 sec

Status code distribution:
  [200] 5000 responses
```

### TS: POST /history (cached)

```
Summary:
  Success rate:	100.00%
  Total:	0.5557 sec
  Slowest:	0.0651 sec
  Fastest:	0.0008 sec
  Average:	0.0055 sec
  Requests/sec:	8997.3221

  Total data:	341.80 KiB
  Size/request:	70 B
  Size/sec:	615.05 KiB

Response time histogram:
  0.001 sec [1]    |
  0.007 sec [4608] |■■■■■■■■■■■■■■■■■■■■■■■■■■■■■■■■
  0.014 sec [358]  |■■
  0.020 sec [4]    |
  0.027 sec [4]    |
  0.033 sec [4]    |
  0.039 sec [4]    |
  0.046 sec [4]    |
  0.052 sec [4]    |
  0.059 sec [4]    |
  0.065 sec [5]    |

Response time distribution:
  10.00% in 0.0047 sec
  25.00% in 0.0048 sec
  50.00% in 0.0050 sec
  75.00% in 0.0053 sec
  90.00% in 0.0067 sec
  95.00% in 0.0087 sec
  99.00% in 0.0096 sec
  99.90% in 0.0595 sec
  99.99% in 0.0651 sec


Details (average, fastest, slowest):
  DNS+dialup:	0.0003 sec, 0.0001 sec, 0.0008 sec
  DNS-lookup:	0.0000 sec, 0.0000 sec, 0.0001 sec
  First byte:	0.0055 sec, 0.0008 sec, 0.0651 sec

Status code distribution:
  [200] 5000 responses
```

Warm-up response (TS): `{"start":"2024-01-12","end":"2024-01-18","fetched":0,"fromCache":true}`

