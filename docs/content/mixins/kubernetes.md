---
title: kubernetes mixin
description: Manage a set of Kubernetes manifests using the kubectl CLI
---

<img src="/images/mixins/kubernetes.svg" class="mixin-logo" style="width: 150px"/>

Manage a set of Kubernetes manifests using the [kubectl CLI](https://kubernetes.io/docs/reference/kubectl/).

Source: https://github.com/getporter/kubernetes-mixin

### Install or Upgrade

```shell
porter mixin install kubernetes
```

### Install or Upgrade canary version

```shell
porter mixin install kubernetes --version canary --url https://cdn.porter.sh/mixins/kubernetes
```

### Install or Upgrade from feed-url

```shell
porter mixin install kubernetes --feed-url https://cdn.porter.sh/mixins/atom.xml
```

### Manually Install or Upgrade with a specific version from github

```shell
porter mixin install kubernetes --version $VERSION --url https://github.com/getporter/kubernetes-mixin/releases/download
```

### Examples

### Mixin Configuration

#### Kubernetes client version

```yaml
- kubernetes:
    clientVersion: v1.15.5
```

### Mixin Actions Syntax

During `porter build`, Porter copies the files from your bundle directory (excluding entries in [`.dockerignore`](/docs/bundle/dockerignore/)) into `/cnab/app` inside the bundle image—the directory required by the [CNAB specification](https://cnab.io)—and sets `WORKDIR /cnab/app` in the generated Dockerfile.

Because Porter runs bundle actions with `/cnab/app` as the working directory, prefer **relative paths** (such as `manifests/hello`) in `manifests` rather than hardcoding `/cnab/app/manifests/hello`. Both relative and absolute paths are supported by the mixin, and relative paths keep `porter.yaml` decoupled from the internal container layout. To exclude files from the bundle image, use [`.dockerignore`](/docs/bundle/dockerignore/); to install extra tools or copy additional files into custom locations, use a [custom Dockerfile](/docs/bundle/custom-dockerfile/) (`dockerfile: template.Dockerfile` for additive template customization, or `dockerfileMode: raw` for full control over which files are copied).

#### Install Action

```yaml
install:
  - kubernetes:
      description: "Install Hello World App"
      manifests:
        - manifests/hello
      wait: true
```

#### Upgrade Action

```yaml
upgrade:
  - kubernetes:
      description: "Upgrade Hello World App"
      manifests:
        - manifests/hello
      wait: true
```

#### Uninstall Action

```yaml
uninstall:
  - kubernetes:
      description: "Uninstall Hello World App"
      manifests:
        - manifests/hello
      wait: true
```

#### Outputs

The mixin supports extracting resource metadata from Kubernetes as outputs.

```yaml
outputs:
    - name: NAME
      resourceType: RESOURCE_TYPE
      resourceName: RESOURCE_TYPE_NAME
      namespace: NAMESPACE
      jsonPath: JSON_PATH_DEFINITION
```
