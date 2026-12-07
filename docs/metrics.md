# Hostpath Provisioner Metrics

| Name | Kind | Type | Description |
|------|------|------|-------------|
| kubevirt_hpp_pool_path_shared_with_os | Metric | Gauge | HPP pool path sharing a filesystem with OS, fix to prevent HPP PVs from causing disk pressure and affecting node operation |
| kubevirt_hpp_volume_quota_bytes | Metric | Gauge | HPP volume quota bytes set by the PVC request limit field |

## Developing new metrics

All metrics documented here are auto-generated and reflect exactly what is being
exposed. After developing new metrics or changing old ones please regenerate
this document.
