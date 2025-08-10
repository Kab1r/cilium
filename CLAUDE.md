# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Development Commands

### Build Commands
- `make` or `make all` - Default target: precheck -> build -> postcheck
- `make build` - Build all Cilium components
- `make build-container` - Build cilium-agent container components
- `make build-container-operator` - Build cilium-operator container components
- `make build-container-clustermesh-apiserver` - Build clustermesh-apiserver container components

### Testing Commands
- `make tests-privileged` - Run Go tests including privileged tests (requires elevated privileges)
- `make integration-tests` - Run non-privileged integration tests with kvstore
- `make run_bpf_tests` - Build and run BPF unit tests in container
- `make bench` - Run benchmarks
- **Important**: Tests reference external testing documentation at https://docs.cilium.io/en/latest/contributing/testing/

### Code Quality Commands
- `make lint` - Run golangci-lint and custom linters
- `make golangci-lint` - Run golangci-lint only
- `make govet` - Run go vet
- `make gofmt` - Format Go code
- `make precheck` - Run pre-build validation checks
- `make postcheck` - Run post-build checks (update-cmdref, docs)

### Kind Development (Local Kubernetes)
- `make kind` - Create kind cluster for development
- `make kind-image` - Build and import images into kind
- `make kind-install-cilium` - Install local Cilium version
- `make kind-install-cilium-fast` - Fast install using volume-mounted binaries
- `make kind-down` - Destroy kind cluster

### Cleanup Commands
- `make clean` - Clean build artifacts
- `make veryclean` - Clean all container images and build cache

## Architecture Overview

Cilium is an eBPF-based networking, observability, and security platform for cloud native environments. The codebase is organized around several core components:

### Core Components

**Agent (`daemon/`)**: The main Cilium agent that runs on each node. Entry point in `daemon/main.go` creates a Hive-based application with all agent cells.

**Operator (`operator/`)**: Cluster-wide controller managing Kubernetes resources. Entry point in `operator/main.go` also uses Hive architecture.

**BPF Programs (`bpf/`)**: eBPF programs that implement the dataplane:
- `bpf_lxc.c` - Container/pod datapath
- `bpf_host.c` - Host network datapath  
- `bpf_xdp.c` - XDP programs for high-performance packet processing
- `bpf_sock.c` - Socket-level load balancing
- `lib/` - Shared BPF libraries and headers

**CLI Tools**: 
- `cilium-dbg/` - Debug CLI for troubleshooting
- `cilium-cli/` - Main CLI for installation and management
- `hubble/` - Observability CLI

### Key Packages (`pkg/`)

**Core Infrastructure**:
- `hive/` - Dependency injection framework used throughout
- `datapath/` - Datapath management and configuration
- `bpf/` - BPF map management and operations
- `endpoint/` - Pod/container endpoint lifecycle management
- `policy/` - Network policy engine
- `loadbalancer/` - Service load balancing
- `ipcache/` - IP to identity mapping cache

**Cloud Integration**:
- `aws/`, `azure/`, `alibabacloud/` - Cloud provider integrations
- `ipam/` - IP address management
- `k8s/` - Kubernetes integration

**Observability & Security**:
- `hubble/` - Network observability platform
- `auth/` - Authentication and identity management  
- `monitor/` - Event monitoring and flow visibility

**Networking**:
- `clustermesh/` - Multi-cluster networking
- `bgpv1/` - BGP routing integration
- `proxy/` - L7 proxy management (Envoy)
- `envoy/` - Envoy proxy configuration

## Build System Notes

- Uses Go modules (`go.mod`) with vendored dependencies
- BPF programs built with custom Makefile system (`bpf/Makefile.bpf`)
- Container images built via Docker/Podman with multi-stage builds
- Code generation for APIs, Kubernetes clients, and BPF headers
- Extensive use of build tags for conditional compilation

## Development Workflow

1. **Setup**: Use `make dev-doctor` to validate development environment
2. **Build**: Run `make build` to build all components
3. **Test Locally**: Use kind cluster with `make kind` and `make kind-install-cilium-fast`  
4. **Code Quality**: Always run `make lint` and `make precheck` before committing
5. **BPF Changes**: Use `make run_bpf_tests` to test BPF program changes

## Important Notes

- The project uses a "Hive" dependency injection pattern extensively
- BPF programs require specific kernel versions and capabilities
- Many tests require privileged access for BPF operations
- Container development workflow is preferred over local binary execution
- Extensive CI/CD integration with GitHub workflows in `.github/`