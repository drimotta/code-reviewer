BINARY := bin/code-reviewer
EVAL_BINARY := bin/code-reviewer-eval

.PHONY: build build-eval test vet eval clean

build:
	@mkdir -p $(dir $(BINARY))
	go build -o $(BINARY) ./cmd/code-reviewer

build-eval:
	@mkdir -p $(dir $(EVAL_BINARY))
	go build -o $(EVAL_BINARY) ./cmd/code-reviewer-eval

test:
	go test -race ./...

vet:
	go vet ./...

eval: build-eval
	./$(EVAL_BINARY)

clean:
	rm -rf bin
