# Example configuration repository

A small, complete hilo project: one application, three targets, layered data and a chart.

```sh
cd examples/basic
hilo target list
hilo lookup -a web -t stg-us replicas template::env
hilo render -a web -t stg-us -x image=registry.example.com/web:1.2.3
hilo env -a web -t prod-us -x image=registry.example.com/web:1.2.3
hilo lint
hilo target from-branch main
```

Deploying needs a cluster: `hilo deploy -a web -t stg-us` uses the current kubeconfig context, and `prod-us` reaches its EKS cluster through the role in `targets.yaml`.
