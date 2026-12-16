#!/bin/bash
set -e
# Create a self-signed CA
openssl genrsa -out ca.key 2048
openssl req -new -x509 -key ca.key -out ca.crt -subj "/CN=MyCA"
openssl genrsa -out server.key 2048
openssl req -new -key server.key -out server.csr -subj "/CN=test.example.com"
openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial -out server.crt -days 365

# Get base64 CA
CA_B64=$(cat ca.crt | base64 | tr -d '\n')

# Create secret
oc create secret tls my-ext-cert --cert=server.crt --key=server.key
oc patch secret my-ext-cert -p "{\"data\":{\"ca.crt\":\"$CA_B64\"}}"

# Create service and route
oc create service clusterip my-svc --tcp=80:80 --dry-run=client -o yaml | oc apply -f -
oc create route edge my-ext-route --service=my-svc --hostname=test.example.com
oc patch route my-ext-route --type=merge -p '{"spec":{"tls":{"externalCertificate":{"name":"my-ext-cert"}}}}'
