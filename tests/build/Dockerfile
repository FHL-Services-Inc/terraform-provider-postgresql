ARG PGVERSION

# The dummy_seclabel module is built in a stage of its own: the test image only
# needs the shared library (loaded with shared_preload_libraries), not the
# compiler and server headers, which are most of its size.
FROM postgres:${PGVERSION:-latest} AS build

ARG PGVERSION
RUN apt-get update && apt-get install -y build-essential postgresql-server-dev-${PGVERSION:-all}
COPY dummy_seclabel /opt/dummy_seclabel
WORKDIR /opt/dummy_seclabel
RUN make

FROM postgres:${PGVERSION:-latest}

COPY --from=build /opt/dummy_seclabel/dummy_seclabel.so /opt/dummy_seclabel/
