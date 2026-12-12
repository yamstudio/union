module yamstudio.unicorn/deploy

go 1.27

// The one place the toolchain is chosen: CI, the release build and the container test all use exactly this version.
toolchain go1.27.5

require github.com/golang-jwt/jwt/v5 v5.4.0
