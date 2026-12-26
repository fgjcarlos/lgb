# Prometheus alerts

[`alerts.yml`](./alerts.yml) has example alerts for LGB:

| Alert | Fires when |
|---|---|
| `LGBDown` | Prometheus cannot scrape the gateway for 2 minutes. |
| `LGBPLCDisconnected` | A PLC stays disconnected for 2 minutes. |
| `LGBScansStopped` | A connected PLC has not completed a scan for 5 minutes. |
| `LGBReadErrorsRising` | Tag reads of a PLC keep failing for 10 minutes. A tag that does not exist in the controller also does this. |
| `LGBBrokerDisconnected` | The MQTT broker stays disconnected for 2 minutes. |

1. Open `/metrics` and scrape it with the job name `lgb`, as the
   [README](../../README.md#monitoring) shows. A wrong token also fires `LGBDown`.
2. Copy `alerts.yml` next to `prometheus.yml` and add:

   ```yaml
   rule_files:
     - alerts.yml
   ```

3. Raise the 300 seconds of `LGBScansStopped` if a PLC scans less often than that.

Check the file after editing it with `promtool check rules alerts.yml`.
