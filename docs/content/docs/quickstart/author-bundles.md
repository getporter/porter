---
title: "Author a Bundle"
description: "A quickstart for creating, running, and configuring your first Porter bundle"
aliases:
  - /quickstart/author-bundles/
---

The [install-focused quickstart](/docs/quickstart/) shows how to run an existing bundle. This page is for bundle authors: it maps the common decisions in `porter.yaml` to the commands used to build and test a bundle.

For a complete walkthrough, see [Create a Bundle](/docs/getting-started/create-bundle/). Every supported manifest field is listed in the [Porter manifest reference](/docs/bundle/manifest/).

## Create and test a bundle

Run `porter create` in a new directory to generate a working example:

```console
mkdir my-bundle
cd my-bundle
porter create
```

The generated `porter.yaml`, helper script, and Dockerfile template provide a safe starting point. Build the bundle and run its install action:

```console
porter build
porter install my-bundle
```

After changing the bundle, rebuild it and test the upgrade and uninstall paths:

```console
porter build
porter upgrade my-bundle
porter uninstall my-bundle
```

When the bundle is ready to share, publish it to the registry configured in `porter.yaml`:

```console
porter publish
```

Use a test registry and a non-production installation while iterating. The generated example does not allocate cloud resources.

## Decide what belongs in the manifest

The most common authoring settings are:

| Section | Use it to |
| --- | --- |
| `name`, `version`, `description`, `registry` | Identify the bundle and determine where `porter publish` pushes it. |
| `mixins` | Declare the tools used by action steps, such as `exec`, `helm3`, or `terraform`. |
| `install`, `upgrade`, `uninstall` | Define the operations Porter runs for each lifecycle action. |
| `parameters` | Let installers configure non-identity values such as a region, release name, or replica count. |
| `credentials` | Inject person-specific secrets or files, such as a token or kubeconfig, without storing them in installation history. |
| `outputs` | Expose files and values produced by the bundle and pass them to later actions. |
| `state` | Persist bundle state between actions, for example Terraform state. |
| `dependencies` | Declare other bundles whose outputs or lifecycle operations this bundle needs. |

A small manifest can combine these settings as follows:

```yaml
parameters:
  - name: message
    type: string
    default: hello
    env: MESSAGE
    applyTo:
      - install
      - upgrade

credentials:
  - name: kubeconfig
    path: /home/nonroot/.kube/config
    applyTo:
      - install
      - upgrade
      - uninstall

outputs:
  - name: endpoint
    type: string
    path: /cnab/app/endpoint
    applyTo:
      - install
      - upgrade

install:
  - exec:
      description: Run the install helper
      command: ./helpers.sh
      arguments:
        - install
```

This example shows the shape of the settings; the helper script and any output-producing steps still need to implement the operation. See the manifest reference for parameter types, JSON schema validation, output paths, and the exact syntax supported by each mixin.

## Parameters and credentials are different

Use **parameters** for configuration that may be retained with the installation, including sensitive application values that are not tied to one person. Mark sensitive parameters with `sensitive: true` so their values are masked and handled through the configured secret store.

Use **credentials** for identity-dependent material that should be supplied by the person running the action. Credentials are injected as environment variables or files and are not reused as stored installation parameters.

See [Parameters](/docs/quickstart/parameters/) and [Credentials](/docs/quickstart/credentials/) for the user-facing formats and credential-set workflow.

## Pass values between actions

Porter templates can use parameters, credentials, and outputs in action steps. Outputs can also feed parameter sources so a later upgrade or uninstall can recover values created during installation.

For example, an installation endpoint or generated identifier can be written to an output file and restored into a parameter on the next run. See [Using Templates](/docs/development/authoring-a-bundle/using-templates/) and [Persisting Data Between Bundle Actions](/docs/development/authoring-a-bundle/persisting-data/) before designing stateful upgrade or uninstall logic.

## Next steps

- Follow the full [bundle creation walkthrough](/docs/getting-started/create-bundle/).
- Review [bundle metadata, actions, parameters, credentials, and outputs](/docs/bundle/manifest/).
- Learn about [mixins](/mixins/) and [custom Dockerfiles](/docs/bundle/custom-dockerfile/).
- Explore the [Porter examples](https://github.com/getporter/examples) for complete bundles.
