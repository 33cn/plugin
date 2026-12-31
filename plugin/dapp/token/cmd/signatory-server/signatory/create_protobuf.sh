#!/bin/sh
protoc --go_out=paths=source_relative:. config.proto
