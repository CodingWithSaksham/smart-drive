main.go goes in cmd/api folder with all the middleware and routes defined. 
The routes have the events.{Method}("{route}", eventHandler.{handlerFunction}) structure

Handlers:
eventHandler, has all the functions needed for all the routes
healthHandler => copy the setup of auth service for this
cache => copy the setup of auth service for this

Interfaces:
The folder has one interface.go file that defines every method the handlers depend on.

Middleware: do not change let it stay as is STRUCTURALLY

Database
setup gorm in postgres.go with auth-service as reference
setup redis client in redis.go with auth-service as reference

Models:
Should have a go file for every pg table nd create the schema of all the objects, check models/user.go in auth-service as reference

Repository:
For every table a {table_Name}_repository, it should have functions for CRUD operations, setup basic CRUD operations in it with auth-service as reference 

Service:
Simply create a jwks-service.go file that has the jwk setup function that stores the response from auth-service in redis. (already done in middlewares. Turn it into a middleware to a function in this)
Also have a function for jws validation using said redis value. The function already exists in the middleware. Let it stay as the middleware but put the service functionailty itself in this function

Here are the routes and data model you should now use the data as in the aforementioned file system

Tables(id auto-assumed)
Events => event_name(string, pkey, unique), photo_count(number)
Photo_faces => photo_name(fkey, string) user_id(fkey, string) event_name(fkey, string) confidence(number) matched_at(timestamp)
Uplaods => photo_name(string, pkey), event_name(string, fkey), upload_status(enum pending/uploaded)

Routes
POST /event
- takes a string for event name and inserts it into the events table with photo count initially as 0
GET /upload_link
- takes event_name and count as params
- event name must be an existing string and count a number from 1 to 100
- returns count upload links for the cloud bucket(send random text right now) and a batch_id (b64 of the event_name)

NOTE: 
Do not change existing functionality of the service but strictly change the code around in different files following the aformeentioned file system
Properly comment the code and mention what file is imported code being used from
Add a local exception for the jwks fetch code, that try catchs if the auth service fetch is working, if not it generates a sample jwk itself 