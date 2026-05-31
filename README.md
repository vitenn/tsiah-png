# LINE Bot Project: 飽聲大帝

A vibe coding final project for the course Computer Programming II (2026 Spring Semester).  
This project uses **Go** and **C++** as main programming languages. 

## I. Features
### 1. Meals Radar (食肆雷達)
The bot would receive the location of the user and calculate nearby restaurants, then send the restaurant information to the user.  

The list ofrestaurant information would be randered as a flex message carousel, including the name, tags, distance from the user's location, and a hyperlink to Google Maps navigation.  

### 2. Puah-Pue (跋桮)
This feature is based on "Meal Radar". After organizing the list of nearby restaurants, the bot will randomly select one restaurant and send its information to the user.  

This feature is designed to help users make quick decisions when they are unsure about where to eat.

### 3. Tsiah-png Notifications (食飯通知)
The bot will send notofications to users at **08:00**, **12:30**, and **19:30** to remind them to have a meal.  

This feature is able to turn on/off by tapping the "通知設定" button in the rich menu.  

### 4. Rewards Notifications (獎勵通知)
The bot would send a notification to users when they navigate to the same restaurant for every 30 times, which is designed to encourage users to explore more restaurants.  

## II. How to Build and Run
### Step 1. Build the Go server

> You can directly run the **makefile** to compile Go and C++ file. 

1. Ensure Go 1.26 or later is installed.
2. Run:
```sh
go mod tidy;
go build -o tsiah-png;
```

### Step 2. Build the C++ engine
The C++ engine source is located in `cpp/engine.cpp`. Compile it into an executable named `engine`:
```sh
g++ -O2 cpp/engine.cpp -o engine
``` 

### Step 3. Set the Environment Variables
Set the **LINE** credentials before running the Go server.  
As this project also uses **Google Maps API** to fetch restaurant data, you also need to set the Google Maps API key as an environment variable.
```sh
export LINE_CHANNEL_ACCESS_TOKEN="your_token";
export LINE_CHANNEL_SECRET="your_secret";
export GOOGLE_MAPS_API_KEY="your_google_maps_api_key";
```
> Environment Variable File `token.env` can be created to place these commands for your convenience. 

### Step 4. Run the bot
> If you have edited `rich_menu.json` or `rich_menu.png` , please run the command `./push_rich_menu` or `make menu` at first to ensure the rich menu up to date.

```sh
./tsiah-png
```

---
### Recommendation for `.gitignore`  
To keep your repository clean and avoid committing sensitive information, consider adding the following lines to your `.gitignore` file:

```# .gitignore
# Ensure the repository is clean 
# and keep the gitignore file safe. 
# 
.gitignore
.DS_Store

# API token files
#
token.env
*.env

# Executable files
#
main
engine
tsiah-png

# To check if the LINE Channel Secret is correct. 
# The backend will write the received signature 
# and request body into these two files. 
#
body.json
body.sig

# Store restaurant data, which may be updated frequently. 
# 
restaurant.txt
*.txt

# Record the click counts of restaurants, 
# which will trigger a notification when reaching 30. 
# 
dine_counts.json    

# Notifications preferences. 
# 
notify_prefs.json
```

### Notes
- The Go server calls `./engine` , which is a C++ executable file, with latitude and longitude to calculate nearby restaurants.

- Keep the file `engine` in the same working directory with the Go executable file `tsiah-png` to ensure proper running.
