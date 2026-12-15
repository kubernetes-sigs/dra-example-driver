# SR-IOV Shared Consumable Capacity Example

This example demonstrates the **DRASharedConsumableCapacity** configuration for
an SR-IOV NIC model.

- A Physical Function (PF) exposes shared bandwidth
- Virtual Function (VF) devices consume from that shared bandwidth pool
- The `ResourceClaimTemplate` requests a VF and declares the PF bandwidth
  requirement through the DRA capacity request API

**Setup**: One pod with one container requesting a VF plus `50G` of PF
bandwidth.

## Overview

```mermaid
graph TD
    subgraph Node["Node"]
        subgraph PF["PF (100G bandwidth)"]
            VF0["VF-0"]
            VF1["VF-1"]
            VF2["VF-2"]
        end
    end

    subgraph Pod0["pod0"]
        C0["ctr0"]
    end

    VF0 --> C0
```

## Requirements

### Cluster Requirements
- Kubernetes >= 1.38 with the `DRASharedConsumableCapacity` feature gate enabled

### Driver Requirements
- Profile: `sriov`
- VFs: at least 3

## Prerequisites

Install the driver with the `sriov` profile:

```bash
helm upgrade -i \
  --create-namespace \
  --namespace dra-example-driver \
  --set deviceProfile=sriov \
  --set kubeletPlugin.numDevices=4 \
  dra-example-driver \
  deployments/helm/dra-example-driver
```

## Running the Example

Apply the example:

```bash
cd demo/examples/sriov-shared-capacity && kubectl apply -f sriov-shared-capacity.yaml
```

Verify the pod is running:

```bash
kubectl get pods -n sriov-shared-capacity
```

Expected: `pod0` is `Running`.

## Expected Output

Check that the pod received an SR-IOV device allocation:

```bash
kubectl logs -n sriov-shared-capacity pod0 -c ctr0 | grep SRIOV_DEVICE
```

Expected output should show the allocated SR-IOV device information for the
container. For example:

```
declare -x SRIOV_DEVICE_0="vf-0"
declare -x SRIOV_DEVICE_VF_0_RESOURCE_CLAIM="<claim-uid>"
```

## Cleanup

```bash
cd demo/examples/sriov-shared-capacity && kubectl delete -f sriov-shared-capacity.yaml
```

To uninstall the driver:

```bash
helm uninstall -n dra-example-driver dra-example-driver
```
