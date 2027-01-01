# KueueViz 

KueueViz is a visualization dashboard designed to provide real-time insights into Kueue, a Kubernetes-native job queueing system. It offers an intuitive UI to monitor workload statuses, queue utilization, resource allocation, and scheduling efficiency.

![KueueViz Dashboard](./assets/kueueviz.png)

## Unschedulable pods

For an **Admitted** Workload, the Dashboard shows how many visible pending pods the
Kubernetes scheduler reports as **Unschedulable**. Expand the row for pod names
and hover over a reason for the scheduler's message. On the Workloads page, select
a namespace to see these counts. Counts there refresh with workload updates;
if pod access is unavailable, the page still shows workloads and explains the omission.

# Installation
To install KueueViz, just follow the [installation guide](INSTALL.md).

# Contribution
If you want to contribute to `KueueViz` please follow the 
[contributing guide](CONTRIBUTING.md)


