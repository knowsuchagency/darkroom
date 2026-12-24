# Go and bun run inside the isb sandbox (isb.yaml), never on the host
# (scripts/sandbox.sh); a claude.ai cloud session runs them directly. The image
# is built by isb, in its own build sandbox.

.PHONY: setup check test build image plan deploy logs

setup:
	scripts/setup.sh

# vet and test
check:
	scripts/sandbox.sh 'go vet ./... && go test ./...'

test:
	scripts/sandbox.sh 'go test ./...'

build:
	scripts/sandbox.sh 'go build -o bin/darkroom .'

image:
	scripts/image.sh

# show what a deploy would change
plan:
	scripts/alchemy.sh plan --stage prod

# build the image, then deploy the stack with Alchemy
deploy: image
	scripts/alchemy.sh deploy --stage prod --yes

# follow the running stack's logs
logs:
	isb --org "$${ISB_ORG:-default}" stack logs darkroom darkroom -f
