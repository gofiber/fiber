---
id: advance-format
title: 🐛 Advanced Format
description: >-
  Learn how to use MessagePack (MsgPack) and CBOR for efficient binary serialization in Fiber applications.
sidebar_position: 10
---

## MsgPack

Fiber lets you use MessagePack for efficient binary serialization. Use one of the popular Go libraries below to encode and decode data in handlers.

- Fiber recognizes the `application/vnd.msgpack` content type when binding, but it bundles no MsgPack implementation. Until you set `MsgPackEncoder` and `MsgPackDecoder`, `Bind().MsgPack()`, `Ctx.MsgPack()` and `Ctx.AutoFormat()` for a MsgPack `Accept` header return an error. See the [Binding documentation](../api/bind.md#msgpack) for details.
- Use `Bind().MsgPack()` to bind data to structs, similar to JSON. `Ctx.AutoFormat()` responds with MsgPack when the `Accept` header is `application/vnd.msgpack`. See the [AutoFormat documentation](../api/ctx.md#autoformat) for more.
- Your `MsgPackDecoder` gets a request body only once Fiber has checked it: the body has to start with a complete MessagePack value whose arrays and maps nest at most 10,000 deep, and any other fails the bind. A decoder trusts what the body says about its lengths, and may allocate the memory or recurse for it before it finds the data missing. An empty body is left to the decoder. To read a body that wraps the value in something else, such as encryption, use a [custom binder](../api/bind.md#custom).

### Recommended Libraries

- [github.com/vmihailenco/msgpack/v5](https://pkg.go.dev/github.com/vmihailenco/msgpack/v5): a widely used, feature-rich MsgPack library.
- [github.com/shamaton/msgpack/v3](https://pkg.go.dev/github.com/shamaton/msgpack/v3): a high-performance MsgPack library.

### Installation

Install either library using:

```bash
go get github.com/vmihailenco/msgpack/v5
# or
go get github.com/shamaton/msgpack/v3
```

> **Note:** Fiber doesn't bundle a MsgPack implementation because it's outside the Go standard library. The two libraries above are widely used and well maintained.

### Example: Using `shamaton/msgpack/v3`

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/shamaton/msgpack/v3"
)

type User struct {
    Name string `msgpack:"name"` // tag may vary depending on your MsgPack library
    Age  int   `msgpack:"age"`
}

func main() {
    app := fiber.New(fiber.Config{
        // Required for MsgPack: Fiber ships no default encoder/decoder
        MsgPackEncoder: msgpack.Marshal,
        MsgPackDecoder: msgpack.Unmarshal,
    })

    app.Post("/msgpack", func(c fiber.Ctx) error {
        var user User
        if err := c.Bind().MsgPack(&user); err != nil {
            return err
        }
        // Content type will be set automatically to application/vnd.msgpack
        return c.MsgPack(user)
    })

    app.Listen(":3000")
}
```

## CBOR

Fiber doesn't ship with a CBOR implementation. Use a library such as [fxamacker/cbor](https://github.com/fxamacker/cbor) to add encoding and decoding. Until you set `CBOREncoder` and `CBORDecoder`, `Bind().CBOR()`, `Ctx.CBOR()` and `Ctx.AutoFormat()` for a CBOR `Accept` header return an error.

- Use `Bind().CBOR()` to bind CBOR to structs. `Ctx.AutoFormat()` replies with CBOR when the `Accept` header is `application/cbor`. See the [AutoFormat documentation](../api/ctx.md#autoformat) for details.

```bash
go get github.com/fxamacker/cbor/v2
```

Configure Fiber with the chosen library:

```go
import (
    "github.com/gofiber/fiber/v3"
    "github.com/fxamacker/cbor/v2"
)

func main() {
    app := fiber.New(fiber.Config{
        CBOREncoder: cbor.Marshal,
        CBORDecoder: cbor.Unmarshal,
    })

    type User struct {
        Name string `cbor:"name"`
        Age  int    `cbor:"age"`
    }

    app.Post("/cbor", func(c fiber.Ctx) error {
        var user User
        if err := c.Bind().CBOR(&user); err != nil {
            return err
        }

        // Content type will be set automatically to application/cbor
        return c.CBOR(user)
    })

    app.Listen(":3000")
}
```
