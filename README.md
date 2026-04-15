# wasmserve2

**wasmserve2** is based on [wasmserve](https://github.com/hajimehosshi/wasmserve) by Hajime Hoshi.

It serves and rebuilds your Go WASM projects on the fly.

## Installation

```shell
go install github.com/andrylavr/wasmserve2@latest
```

## Example

```shell
go install github.com/andrylavr/wasmserve2@latest
cd ~/Projects
git clone https://github.com/hajimehoshi/ebiten
cd ebiten/examples/particles
wasmserve2 -http :9191
```

## Requirements

**wasmserve2** must be run from:
- A directory containing `go.mod`, **or**
- Any subdirectory of a directory containing `go.mod`

This ensures the tool can automatically detect and rebuild your Go WASM project.


## Usage

```shell
Usage of wasmserve2:
  -allow-origin string
        Allow specified origin (or * for all origins) to make requests to this server
  -dirs string
        Static file search directories (comma-separated) (default ".:common:static")
  -http string
        HTTP bind address to serve (default ":8080")
  -overlay string
        Overwrite source files with a JSON file (see https://pkg.go.dev/cmd/go for more details)
  -tags string
        Build tags
```

## Features

The main difference from [wasmserve](https://github.com/hajimehoshi/wasmserve) is that **wasmserve2** can serve static files from multiple directories, not just the current directory.