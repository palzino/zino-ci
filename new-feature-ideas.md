here is a list of features and their behaviours that I would like to see:

Hot reload config:
    - end point that triggers hot reload of config
self rebuild:
    - when updates are made to this app they require me to run the makefile after commited to github, would be nice if it can manage its own life cycle.
otel instrumentation:
    - get logs, metrics and traces for jobs and each stage so we can have a nice grafana dashboard for overview of the app. 
    - current jobs running, total number of jobs performed, total errored jobs, total sucessful jobs. popular job types, latency by job type.
adding oauth:
    - I use authentik for self-hosted apps such as this, want to add oauth login for the frontend ui access, so my existing authentik credentials can be used.
job retry:
    - currently need to login to github or gitea and manually run jobs if there is an error, would be nice if I can retry the deploy stage manually or run a manual deploy action if needed.


docker pull grafana/mcp-grafana
docker run --rm -p 8000:8000 -e GRAFANA_URL=192.168.0.243:3000 -e GRAFANA_SERVICE_ACCOUNT_TOKEN=glsa_zArqi32pQbqRGK8KSIldEwFdCOlx9ERr_2036d782 grafana/mcp-grafana