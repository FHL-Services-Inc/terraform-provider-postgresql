#!/bin/bash

export TF_ACC=true
export PGHOST=localhost
export PGPORT=${TESTACC_PORT:-25432}
export PGUSER=postgres
export PGPASSWORD=postgres
export PGSSLMODE=disable
export PGSUPERUSER=true
