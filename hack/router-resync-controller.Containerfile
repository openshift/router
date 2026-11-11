FROM registry.access.redhat.com/ubi9/python-312:latest
COPY --chmod=0755 oc resync-agent /usr/local/bin/
COPY --chmod=0644 router-resync-test.py router-resync-server.py /opt/resync/
