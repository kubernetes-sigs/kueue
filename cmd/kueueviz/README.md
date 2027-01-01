# KueueViz 

KueueViz is a visualization dashboard designed to provide real-time insights into Kueue, a Kubernetes-native job queueing system. It offers an intuitive UI to monitor workload statuses, queue utilization, resource allocation, and scheduling efficiency.

![KueueViz Dashboard](./assets/kueueviz.png)

## Finding a workload

The Dashboard and Workloads tables show newly created Workloads first, including
those still waiting for admission. Search by Workload name or owner (for example,
`RayJob/train`), or combine namespace, status, local queue, admitted cluster
queue, and preemption filters. The admitted cluster queue filter uses the queue
recorded in the Workload's admission; pending Workloads without a reservation
can still be found by local queue.

**Created** is when the Workload object was created. **Admitted at** is the
time of its latest true admission condition, which can change on readmission.
The Dashboard also shows **First pod start**, the earliest start time reported
by a currently visible pod that the dashboard can match to the Workload. It
matches batch Job pods by controller UID and pod groups (including StatefulSets
and LeaderWorkerSets) by Workload name. Other integrations, such as RayJob and
JobSet, can therefore show a dash even when their pods are running. Deleted
pods and pods the viewer cannot see do not contribute. Times are shown in the
browser's local time zone; hover for UTC.

# Installation
To install KueueViz, just follow the [installation guide](INSTALL.md).

# Contribution
If you want to contribute to `KueueViz` please follow the 
[contributing guide](CONTRIBUTING.md)


