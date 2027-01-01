module capsulad/apps/cadence

go 1.22

require (
	capsulad/sdk v0.0.0
	google.golang.org/protobuf v1.35.1
)

require github.com/hajimehoshi/go-mp3 v0.3.4 // indirect

replace capsulad/sdk => ../../sdk/go
