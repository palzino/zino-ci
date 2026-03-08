I want to build a lightweight ci-cd platform for org which does the following:

Has a webhook endpoint which listents for http requests
based on that request it will restart a docker container, systemd service, alpine service, run a script on the host of the box it runs on.

Runs internally on a private network, but accepts external requests on a single endpoint, which takes in enough details to update and restart the required service.

Example workflows:

/Users/nino/Documents/Gitea/ZinoHub - within each app folder there is a file called deployment-procedure.md which explains each service and its current deployment pipeline, has a makefile which is also used for some quick short hand automations but not fully comprehensive, most of it is manually deployed via ssh.

/Users/nino/Documents/GitHub/marketplays contains a deployment procedure with how its deployed and managed.



