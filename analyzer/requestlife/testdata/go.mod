module fiberlint.test

go 1.26

require (
	github.com/gofiber/fiber/v3 v3.0.0
	github.com/gofiber/utils/v2 v2.0.0
	github.com/valyala/fasthttp v1.0.0
)

replace (
	github.com/gofiber/fiber/v3 => ./stubs/fiber
	github.com/gofiber/utils/v2 => ./stubs/utils
	github.com/valyala/fasthttp => ./stubs/fasthttp
)
